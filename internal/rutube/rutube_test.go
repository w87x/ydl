package rutube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/w87x/ydl/internal/extract"
)

// The tests stub both hops the extractor makes — the play API and the
// master manifest — with one httptest server and a rewriting transport.

func TestSuitable(t *testing.T) {
	e := New()
	yes := []string{
		"https://rutube.ru/video/8bb98f9a4f6f58d8c76d473c9308fadf/",
		"https://www.rutube.ru/video/8bb98f9a4f6f58d8c76d473c9308fadf/?p=1",
	}
	no := []string{
		"https://www.youtube.com/watch?v=abc",
		"https://rutube.ru/video/too-short/",
		"https://rutube.ru/video/8bb98f9a4f6f58d8c76d473c9308fadg/", // g is not hex
		"https://rutube.ru/play/embed/8bb98f9a4f6f58d8c76d473c9308fadf/",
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
  "video_id": "8bb98f9a4f6f58d8c76d473c9308fadf",
  "title": "Test episode",
  "description": "A description",
  "duration": 4585400,
  "author": {"id": 1, "name": "Test channel"},
  "video_balancer": {
    "m3u8": "https://bl.rutube.ru/route/test.m3u8?guids=abc"
  }
}`

// the real balancer lists every rendition twice, one CDN each — the
// dedupe is part of the contract under test
const masterPlaylist = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=261000,CODECS="avc1.42c014, mp4a.40.2",RESOLUTION=256x144
https://river-1.rutube.ru/hls-vod/a.mp4.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=261000,CODECS="avc1.42c014, mp4a.40.2",RESOLUTION=256x144
https://river-dth.rtbcdn.ru/hls-vod/a.mp4.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=424000,CODECS="avc1.42c01f, mp4a.40.2",RESOLUTION=426x240
https://river-1.rutube.ru/hls-vod/b.mp4.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=791000,CODECS="avc1.4d401f, mp4a.40.2",RESOLUTION=640x360
https://river-1.rutube.ru/hls-vod/c.mp4.m3u8
`

func TestExtract(t *testing.T) {
	var gotPath, gotReferer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/route/test.m3u8" {
			w.Write([]byte(masterPlaylist))
			return
		}
		gotPath = r.URL.Path
		gotReferer = r.Header.Get("Referer")
		w.Write([]byte(apiResponse))
	}))
	defer srv.Close()

	e := New()
	e.Client = &http.Client{Transport: &rewriteTransport{base: srv.Client().Transport, target: srv.URL}}

	v, err := e.Extract(context.Background(), "https://rutube.ru/video/8bb98f9a4f6f58d8c76d473c9308fadf/")
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != "8bb98f9a4f6f58d8c76d473c9308fadf" || v.Title != "Test episode" || v.Uploader != "Test channel" {
		t.Fatalf("metadata mismatch: %+v", v)
	}
	// the API speaks milliseconds; the model speaks seconds
	if v.DurationSec != 4585 {
		t.Fatalf("duration: %d", v.DurationSec)
	}
	if gotPath != "/api/play/options/8bb98f9a4f6f58d8c76d473c9308fadf/" {
		t.Fatalf("api call shape wrong: %s", gotPath)
	}
	if gotReferer != "https://rutube.ru/video/8bb98f9a4f6f58d8c76d473c9308fadf/" {
		t.Fatalf("the play API needs the page as Referer, got %q", gotReferer)
	}
	// 4 variant lines, one duplicate height: 3 formats
	if len(v.Formats) != 3 {
		t.Fatalf("want 3 formats after CDN dedupe, got %d: %+v", len(v.Formats), v.Formats)
	}
	byID := map[string]extract.Format{}
	for _, f := range v.Formats {
		byID[f.FormatID] = f
	}
	if f := byID["hls-360"]; f.Height != 360 || !f.Muxed() || f.Protocol != extract.ProtocolHLS {
		t.Fatalf("360 format wrong: %+v", f)
	}
	if f := byID["hls-144"]; f.URL != "https://river-1.rutube.ru/hls-vod/a.mp4.m3u8" {
		t.Fatalf("dedupe must keep the first CDN of a height: %+v", f)
	}
}

func TestExtractRefusedAndEmpty(t *testing.T) {
	// an API 404 is a not-found video, not a crash
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	e := New()
	e.Client = &http.Client{Transport: &rewriteTransport{base: srv.Client().Transport, target: srv.URL}}
	if _, err := e.Extract(context.Background(), "https://rutube.ru/video/8bb98f9a4f6f58d8c76d473c9308fadf/"); err == nil {
		t.Fatal("a 404 play API must be an error")
	}

	// a video with no balancer URL (DRM, region lock) refuses honestly
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"video_id": "8bb98f9a4f6f58d8c76d473c9308fadf", "title": "Locked"}`))
	}))
	defer empty.Close()
	e2 := New()
	e2.Client = &http.Client{Transport: &rewriteTransport{base: empty.Client().Transport, target: empty.URL}}
	if _, err := e2.Extract(context.Background(), "https://rutube.ru/video/8bb98f9a4f6f58d8c76d473c9308fadf/"); err == nil {
		t.Fatal("a video without a stream must refuse with an explanation")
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
