package dailymotion

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/w87x/ydl/internal/extract"
)

// The tests stub the Graph API with httptest and pin the URL shapes the
// extractor accepts plus the qualities-to-formats mapping.

func TestSuitable(t *testing.T) {
	e := New()
	yes := []string{
		"https://www.dailymotion.com/video/x8kxyz2",
		"https://dailymotion.com/video/x8kxyz2_some-title-slug",
		"https://dai.ly/x8kxyz2",
		"https://www.dailymotion.com/video/x8kxyz2?playlist=x1",
	}
	no := []string{
		"https://www.youtube.com/watch?v=abc",
		"https://www.dailymotion.com/playlist/x1",
		"https://example.com/file.mp4",
	}
	for _, u := range yes {
		if !e.Suitable(u) {
			t.Errorf("Suitable(%s) = false, want true", u)
		}
	}
	for _, u := range no {
		if e.Suitable(u) {
			t.Errorf("Suitable(%s) = true, want false", u)
		}
	}
}

const apiResponse = `{
  "id": "x8kxyz2",
  "title": "A very honest test video",
  "duration": 213,
  "owner": {"screenname": "testuser"},
  "qualities": {
    "auto": [{"type": "application/x-mpegURL", "url": "https://cdn.example/auto.m3u8"}],
    "380": [{"type": "application/x-mpegURL", "url": "https://cdn.example/380.m3u8"}],
    "720": [{"type": "application/x-mpegURL", "url": "https://cdn.example/720.m3u8"},
            {"type": "video/mp4", "url": "https://cdn.example/720.mp4"}],
    "1080": [{"type": "video/mp4", "url": "https://cdn.example/1080.mp4"}]
  }
}`

func TestExtract(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Write([]byte(apiResponse))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	// the extractor targets the real API host; tests cannot reach it, so
	// point the client at the stub through a request rewriting roundtripper
	e.Client = &http.Client{Transport: rewriteTransport{base: srv.Client().Transport, target: srv.URL}}

	v, err := e.Extract(context.Background(), "https://www.dailymotion.com/video/x8kxyz2")
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != "x8kxyz2" || v.Title != "A very honest test video" || v.Uploader != "testuser" {
		t.Fatalf("metadata mismatch: %+v", v)
	}
	if v.DurationSec != 213 {
		t.Fatalf("duration: %d", v.DurationSec)
	}
	// three HLS formats: auto, 380, 720 — the 1080 slot has no HLS stream
	if len(v.Formats) != 3 {
		t.Fatalf("want 3 HLS formats, got %d: %+v", len(v.Formats), v.Formats)
	}
	byID := map[string]extract.Format{}
	for _, f := range v.Formats {
		byID[f.FormatID] = f
	}
	if f := byID["hls-720"]; f.Height != 720 || !f.Muxed() || f.Protocol != extract.ProtocolHLS {
		t.Fatalf("720 format wrong: %+v", f)
	}
	if f := byID["hls-auto"]; f.Height != 0 || !strings.Contains(f.Note, "adaptive") {
		t.Fatalf("auto format wrong: %+v", f)
	}
	if _, ok := byID["hls-1080"]; ok {
		t.Fatal("a quality without an HLS stream must not produce a format")
	}
	if !strings.HasPrefix(gotPath, "/video/x8kxyz2") || !strings.Contains(gotQuery, "fields=") {
		t.Fatalf("api call shape wrong: %s?%s", gotPath, gotQuery)
	}
}

// rewriteTransport sends every request to the stub server, whatever host
// the extractor asked for.
type rewriteTransport struct {
	base   http.RoundTripper
	target string
}

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	stubbed := req.Clone(req.Context())
	stubbed.URL.Scheme = "http"
	stubbed.Host = ""
	stubbed.URL.Host = strings.TrimPrefix(rt.target, "http://")
	if rt.base != nil {
		return rt.base.RoundTrip(stubbed)
	}
	return http.DefaultTransport.RoundTrip(stubbed)
}

func TestExtractVideoNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"code":404,"message":"Not found"}}`))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	e.Client = &http.Client{Transport: rewriteTransport{base: srv.Client().Transport, target: srv.URL}}
	_, err := e.Extract(context.Background(), "https://www.dailymotion.com/video/xmissing")
	if err == nil {
		t.Fatal("a 404 must fail")
	}
	if !strings.Contains(err.Error(), "404") && !strings.Contains(err.Error(), "Not Found") {
		t.Fatalf("error should carry the status: %v", err)
	}
}

func TestVideoID(t *testing.T) {
	cases := map[string]string{
		"https://www.dailymotion.com/video/x8kxyz2":            "x8kxyz2",
		"https://dailymotion.com/video/x8kxyz2_the-title-here": "x8kxyz2",
		"https://dai.ly/x8kxyz2":                               "x8kxyz2",
		"https://www.dailymotion.com/playlist/x1abc":           "",
		"https://www.youtube.com/watch?v=x8kxyz2":              "",
	}
	for raw, want := range cases {
		if got := videoID(raw); got != want {
			t.Errorf("videoID(%s) = %q, want %q", raw, got, want)
		}
	}
}
