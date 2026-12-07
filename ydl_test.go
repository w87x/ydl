package ydl

// Library-face tests: the API another program (atlas) would call,
// driven end to end against a stub extractor and a local httptest
// server — the same trick the CLI tests use, but through Probe and
// Download instead of run(), so the public surface is what is proven.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/w87x/ydl/internal/extract"
)

type stubExtractor struct {
	mu    sync.Mutex
	video *extract.Video
}

func (s *stubExtractor) Suitable(rawURL string) bool {
	return strings.HasPrefix(rawURL, "stub://")
}

func (s *stubExtractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.video == nil {
		return nil, fmt.Errorf("no stub video staged")
	}
	return s.video, nil
}

var (
	stubOnce sync.Once
	stubSite = &stubExtractor{}
)

func stageVideo(t *testing.T, v *extract.Video) {
	t.Helper()
	stubOnce.Do(func() { extract.Register(stubSite) })
	stubSite.mu.Lock()
	stubSite.video = v
	stubSite.mu.Unlock()
}

func fileServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/muxed.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("muxed!", 100)))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestSupportedAndProbe(t *testing.T) {
	srv := fileServer(t)
	stageVideo(t, &extract.Video{
		ID: "stub123", Title: "Stub Title", Uploader: "stubber", DurationSec: 42,
		WebpageURL: "stub://site/stub123",
		Formats:    []extract.Format{{FormatID: "18", Ext: "mp4", URL: srv.URL + "/muxed.mp4", Height: 360, VCodec: "video", ACodec: "audio", Protocol: extract.ProtocolHTTP}},
	})

	if !Supported("stub://site/stub123") {
		t.Fatal("the stub must be claimable")
	}
	// generic claims direct media URLs, so only a page-shaped unknown
	// URL is a meaningful negative here
	if Supported("https://no-such-host.example/watch?v=x") {
		t.Fatal("an unknown page URL must not be claimable")
	}

	v, err := Probe(context.Background(), "stub://site/stub123")
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != "stub123" || v.Title != "Stub Title" || v.Uploader != "stubber" || v.DurationSec != 42 {
		t.Fatalf("metadata mismatch: %+v", v)
	}
	if len(v.Formats) != 1 || v.Formats[0].FormatID != "18" || !v.Formats[0].Muxed() || v.Formats[0].Height != 360 {
		t.Fatalf("format mapping wrong: %+v", v.Formats)
	}
}

func TestDownloadSingleFile(t *testing.T) {
	srv := fileServer(t)
	stageVideo(t, &extract.Video{
		ID: "stub123", Title: "Stub Title",
		Formats: []extract.Format{{FormatID: "18", Ext: "mp4", URL: srv.URL + "/muxed.mp4", Height: 360, VCodec: "video", ACodec: "audio", Protocol: extract.ProtocolHTTP}},
	})

	dir := t.TempDir()
	var calls int
	res, err := Download(context.Background(), "stub://site/stub123", Options{Out: dir + "/", Concurrent: 2}, func(done, total int64) { calls++ })
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 || res.Remuxed {
		t.Fatalf("one plain file expected: %+v", res)
	}
	want := filepath.Join(dir, "Stub Title.mp4")
	if res.Files[0] != want {
		t.Fatalf("file name wrong: %s", res.Files[0])
	}
	data, err := os.ReadFile(want)
	if err != nil || len(data) != 600 {
		t.Fatalf("file content wrong: %d (%v)", len(data), err)
	}
	if calls == 0 {
		t.Fatal("progress must be observed")
	}
}

func TestDownloadRefusesUnknownURL(t *testing.T) {
	if _, err := Download(context.Background(), "https://no-such-host.example/watch?v=x", Options{}, nil); err == nil {
		t.Fatal("an unknown URL must refuse with an explanation")
	}
	if _, err := Probe(context.Background(), "https://no-such-host.example/watch?v=x"); err == nil {
		t.Fatal("probe of an unknown URL must refuse too")
	}
}

// outputPath and sanitizeTitle moved into the library with the
// orchestration; their tests moved with them.

func TestOutputPath(t *testing.T) {
	v := &extract.Video{ID: "abc", Title: "My Video: Fun!!"}
	f := extract.Format{Ext: "mp4"}

	if got := outputPath("", v, f, false, 0); got != "My Video_ Fun__.mp4" {
		t.Fatalf("default path: %q", got)
	}
	dir := t.TempDir()
	if got := outputPath(dir+string(os.PathSeparator), v, f, false, 0); got != filepath.Join(dir, "My Video_ Fun__.mp4") {
		t.Fatalf("dir path: %q", got)
	}
	if got := outputPath("/tmp/opencode/custom.mp4", v, f, false, 0); got != "/tmp/opencode/custom.mp4" {
		t.Fatalf("explicit path: %q", got)
	}
	pairVideo := outputPath(dir+string(os.PathSeparator), v, f, true, 0)
	pairAudio := outputPath(dir+string(os.PathSeparator), v, f, true, 1)
	if !strings.HasSuffix(pairVideo, ".video.mp4") || !strings.HasSuffix(pairAudio, ".audio.mp4") {
		t.Fatalf("pair suffixes: %q %q", pairVideo, pairAudio)
	}
}

func TestSanitizeTitle(t *testing.T) {
	cases := []struct {
		title, want string
	}{
		{"plain", "plain"},
		{"", "abc"},
		{"a/b\\c:d", "a_b_c_d"},
		// Cyrillic and emoji: letters are letters on every modern
		// filesystem, and a name of underscores is a bug, not sanitizing
		{"Трамп отменяет гранты", "Трамп отменяет гранты"},
		{"фильм 🎬 2026", "фильм _ 2026"},
	}
	for _, c := range cases {
		v := &extract.Video{ID: "abc", Title: c.title}
		if got := sanitizeTitle(v); got != c.want {
			t.Errorf("sanitize(%q) = %q, want %q", c.title, got, c.want)
		}
	}
	long := strings.Repeat("x", 300)
	if got := sanitizeTitle(&extract.Video{Title: long}); len(got) != 80 {
		t.Fatalf("title cap not enforced: %d", len(got))
	}
	// the cap must be rune-safe: a 300-rune Cyrillic title cut by bytes
	// would leave an invalid UTF-8 name
	cyr := strings.Repeat("а", 300)
	if got := sanitizeTitle(&extract.Video{Title: cyr}); len([]rune(got)) != 80 || !utf8.ValidString(got) {
		t.Fatalf("rune cap not enforced: %d runes, valid=%v", len([]rune(got)), utf8.ValidString(got))
	}
}
