package vimeo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/w87x/ydl/internal/extract"
)

// The progressive fixture follows the documented schema of the config
// endpoint; the live sample reachable from this network carries an HLS
// master only (an old upload), so the MP4 shape is pinned here and the
// HLS path is additionally covered by the live smoke run.

func TestSuitable(t *testing.T) {
	e := New()
	yes := []string{
		"https://vimeo.com/76979871",
		"https://www.vimeo.com/76979871",
		"https://player.vimeo.com/video/76979871",
		"https://vimeo.com/76979871?autoplay=1",
	}
	no := []string{
		"https://www.youtube.com/watch?v=abc",
		"https://vimeo.com/channels/staffpicks",
		"https://vimeo.com/123",              // too short to be a real id
		"https://vimeo.com/76979871abc",      // not pure digits
		"https://player.vimeo.com/video/abc", // player path with junk id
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

const progressiveConfig = `{
  "video": {"title": "Progressive test", "duration": 62, "owner": {"name": "Test studio"}},
  "request": {"files": {
    "progressive": [
      {"url": "https://vod.example/360.mp4", "quality": "360p", "mime_type": "video/mp4", "width": 640, "height": 360, "fps": 24},
      {"url": "https://vod.example/1080.mp4", "quality": "1080p", "mime_type": "video/mp4", "width": 1920, "height": 1080, "fps": 24}
    ]
  }}
}`

const hlsConfig = `{
  "video": {"title": "Adaptive test", "duration": 62, "owner": {"name": "Vimeo"}},
  "request": {"files": {
    "progressive": [],
    "hls": {
      "default_cdn": "akfire",
      "cdns": {"akfire": {"url": "https://vod-adaptive.example/master.m3u8"}}
    }
  }}
}`

const masterPlaylist = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=261000,CODECS="avc1.42c014, mp4a.40.2",RESOLUTION=256x144
144.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=791000,CODECS="avc1.4d401f, mp4a.40.2",RESOLUTION=640x360
360.m3u8
`

func serveConfig(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/master.m3u8" {
			w.Write([]byte(masterPlaylist))
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func withStub(e *Extractor, srv *httptest.Server) {
	e.Client = &http.Client{Transport: &rewriteTransport{base: srv.Client().Transport, target: srv.URL}}
}

func TestExtractProgressive(t *testing.T) {
	srv := serveConfig(t, progressiveConfig)
	e := New()
	withStub(e, srv)
	v, err := e.Extract(context.Background(), "https://vimeo.com/76979871")
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != "76979871" || v.Title != "Progressive test" || v.Uploader != "Test studio" || v.DurationSec != 62 {
		t.Fatalf("metadata mismatch: %+v", v)
	}
	if len(v.Formats) != 2 {
		t.Fatalf("want 2 formats, got %d: %+v", len(v.Formats), v.Formats)
	}
	f := v.Formats[1]
	if f.FormatID != "mp4-1080" || f.Height != 1080 || f.Protocol != extract.ProtocolHTTP || f.Ext != "mp4" || !f.Muxed() {
		t.Fatalf("1080 format wrong: %+v", f)
	}
	if f.Note != "MP4 1080p" {
		t.Fatalf("note wrong: %+v", f)
	}
}

func TestExtractHLSWhenNoProgressive(t *testing.T) {
	srv := serveConfig(t, hlsConfig)
	e := New()
	withStub(e, srv)
	v, err := e.Extract(context.Background(), "https://player.vimeo.com/video/76979871")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Formats) != 2 {
		t.Fatalf("want 2 HLS formats, got %d: %+v", len(v.Formats), v.Formats)
	}
	if v.Formats[1].FormatID != "hls-360" || v.Formats[1].Protocol != extract.ProtocolHLS {
		t.Fatalf("360 format wrong: %+v", v.Formats[1])
	}
	// vimeo writes variant URIs relative to the master: they must come
	// back resolved against the manifest base, fetchable as-is
	if !strings.HasPrefix(v.Formats[1].URL, "http") || !strings.HasSuffix(v.Formats[1].URL, "/360.m3u8") {
		t.Fatalf("relative variant URIs must resolve against the master URL: %q", v.Formats[1].URL)
	}
}

func TestExtractNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"video": {}, "request": {"files": {}}}`))
	}))
	defer srv.Close()
	e := New()
	withStub(e, srv)
	if _, err := e.Extract(context.Background(), "https://vimeo.com/76979871"); err == nil {
		t.Fatal("a video with no streams must refuse with an explanation")
	}
}

// rewriteTransport sends every request to the stub server, whatever
// host the extractor asked for.
type rewriteTransport struct {
	base   http.RoundTripper
	target string
}

func (t *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = "http"
	req.URL.Host = t.target[len("http://"):]
	if t.base != nil {
		return t.base.RoundTrip(req)
	}
	return http.DefaultTransport.RoundTrip(req)
}
