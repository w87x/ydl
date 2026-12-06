package download

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestDownloadFullFile(t *testing.T) {
	payload := []byte("the quick brown fox jumps over the lazy dog 0123456789")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		w.Write(payload)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "out.bin")
	var calls int32
	if err := Download(context.Background(), srv.Client(), srv.URL, out, func(done, total int64) {
		atomic.AddInt32(&calls, 1)
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("content mismatch: %q", got)
	}
	if calls == 0 {
		t.Fatal("progress callback never fired")
	}
	if _, err := os.Stat(out + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part file must be renamed away on success")
	}
}

// A leftover .part file plus a Range-honoring server must resume from the
// offset instead of restarting — that is the whole point of the .part dance.
func TestDownloadResumesFromPart(t *testing.T) {
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	var sawRange atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHeader := r.Header.Get("Range")
		sawRange.Store(rangeHeader)
		if rangeHeader == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.Write(payload)
			return
		}
		var from int
		fmt.Sscanf(rangeHeader, "bytes=%d-", &from)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)-from))
		w.Write(payload[from:])
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "resumed.bin")
	if err := os.WriteFile(out+".part", payload[:10], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Download(context.Background(), srv.Client(), srv.URL, out, nil); err != nil {
		t.Fatal(err)
	}
	if sawRange.Load() != "bytes=10-" {
		t.Fatalf("expected a resume Range header, got %v", sawRange.Load())
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("resumed content mismatch: %q", got)
	}
}

// A server that ignores Range must not corrupt the file — the engine
// restarts from zero rather than gluing a full body onto a half file.
func TestDownloadRestartsWhenRangeIgnored(t *testing.T) {
	payload := []byte("0123456789abcdefghij")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		w.Write(payload)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "restarted.bin")
	if err := os.WriteFile(out+".part", payload[:5], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Download(context.Background(), srv.Client(), srv.URL, out, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("content mismatch after restart: %q", got)
	}
}

func TestDownloadRetriesOnServerError(t *testing.T) {
	payload := []byte("tiny but precious")
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write(payload)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "retry.bin")
	if err := Download(context.Background(), srv.Client(), srv.URL, out, nil); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("expected a retry, saw %d requests", hits)
	}
}

func TestDownloadFailsAfterRetries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "dead.bin")
	if err := Download(context.Background(), srv.Client(), srv.URL, out, nil); err == nil {
		t.Fatal("expected failure after exhausted retries")
	}
}

func TestDownloadFailsOnClientError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "missing.bin")
	err := Download(context.Background(), srv.Client(), srv.URL, out, nil)
	if err == nil {
		t.Fatal("expected a 404 to fail immediately")
	}
}

func TestFetchRetriesThenSucceeds(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Write([]byte("manifest"))
	}))
	defer srv.Close()

	data, err := Fetch(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "manifest" {
		t.Fatalf("unexpected body %q", data)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("expected exactly one retry, saw %d", hits)
	}
}
