package generic

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/w87x/ydl/internal/extract"
)

// The generic extractor tests cover the three URL families it claims:
// direct files (with HEAD and with a HEAD-rejecting server), m3u8 masters
// and MPD manifests. Everything runs on httptest — no live network.

func TestSuitable(t *testing.T) {
	e := New()
	yes := []string{
		"https://cdn.example/file.mp4",
		"https://cdn.example/file.MOV",
		"https://cdn.example/audio.opus",
		"https://cdn.example/stream.m3u8",
		"https://cdn.example/stream.mpd",
		"https://cdn.example/file.mp4?token=a",
	}
	no := []string{
		"https://www.youtube.com/watch?v=abc",
		"https://cdn.example/page.html",
		"https://cdn.example/",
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

func TestExtractDirectFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "123456")
		w.Write([]byte("data"))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	v, err := e.Extract(context.Background(), srv.URL+"/video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Formats) != 1 {
		t.Fatalf("want one format, got %d", len(v.Formats))
	}
	f := v.Formats[0]
	if f.FormatID != "direct" || f.Ext != "mp4" || !f.Muxed() || f.Filesize != 123456 {
		t.Fatalf("direct format fields wrong: %+v", f)
	}
	if f.Protocol != extract.ProtocolHTTP {
		t.Fatalf("protocol: %s", f.Protocol)
	}
	if v.Title != "video.mp4" {
		t.Fatalf("title from path base: %q", v.Title)
	}
}

func TestExtractDirectAudioFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "999")
		w.Write([]byte("data"))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	v, err := e.Extract(context.Background(), srv.URL+"/track.m4a")
	if err != nil {
		t.Fatal(err)
	}
	f := v.Formats[0]
	if !f.AudioOnly() {
		t.Fatalf("audio extension must be audio-only: %+v", f)
	}
}

// A server that rejects HEAD (405) must still be probeable through the
// one-byte Range fallback.
func TestExtractDirectFileHEADRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-0/77777")
		w.Header().Set("Content-Length", "1")
		w.Write([]byte("x"))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	v, err := e.Extract(context.Background(), srv.URL+"/clip.webm")
	if err != nil {
		t.Fatal(err)
	}
	if v.Formats[0].Filesize != 77777 {
		t.Fatalf("size must come from Content-Range, got %d", v.Formats[0].Filesize)
	}
}

const testMaster = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=500000,RESOLUTION=640x360
360.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1500000,RESOLUTION=1280x720
720.m3u8
`

func TestExtractHLSMaster(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(testMaster))
	})
	mux.HandleFunc("/360.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\na.ts\n#EXT-X-ENDLIST\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	v, err := e.Extract(context.Background(), srv.URL+"/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Formats) != 2 {
		t.Fatalf("want 2 variants, got %d", len(v.Formats))
	}
	seen720 := false
	for _, f := range v.Formats {
		if f.Protocol != extract.ProtocolHLS || !f.Muxed() || f.Ext != "ts" {
			t.Fatalf("variant format fields wrong: %+v", f)
		}
		if f.Height == 720 {
			seen720 = true
			if !strings.HasSuffix(f.URL, "720.m3u8") {
				t.Fatalf("variant URL must point at the sub playlist: %s", f.URL)
			}
		}
	}
	if !seen720 {
		t.Fatal("720 variant missing")
	}
}

func TestExtractHLSSingleMediaPlaylist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\na.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	v, err := e.Extract(context.Background(), srv.URL+"/media.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Formats) != 1 || v.Formats[0].Height != 0 || v.Formats[0].URL != srv.URL+"/media.m3u8" {
		t.Fatalf("single playlist must map to one format: %+v", v.Formats)
	}
}

func TestExtractHLSLiveRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\na.ts\n"))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	_, err := e.Extract(context.Background(), srv.URL+"/live.m3u8")
	if err == nil || !strings.Contains(err.Error(), "live") {
		t.Fatalf("live playlist must be refused honestly: %v", err)
	}
}

const testMPD = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT10S">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v360" bandwidth="400000" height="360" codecs="avc1.4d401e"/>
      <Representation id="v720" bandwidth="1200000" height="720" codecs="avc1.640028"/>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4">
      <Representation id="a128" bandwidth="128000" codecs="mp4a.40.2"/>
    </AdaptationSet>
  </Period>
</MPD>
`

func TestExtractDASH(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(testMPD))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	v, err := e.Extract(context.Background(), srv.URL+"/stream.mpd")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Formats) != 3 {
		t.Fatalf("want one format per representation, got %d", len(v.Formats))
	}
	for _, f := range v.Formats {
		if f.Protocol != extract.ProtocolDash || f.URL != srv.URL+"/stream.mpd" {
			t.Fatalf("dash format must keep the manifest URL: %+v", f)
		}
		switch f.FormatID {
		case "v720":
			if f.Height != 720 || !f.VideoOnly() || f.Ext != "mp4" {
				t.Fatalf("v720 format wrong: %+v", f)
			}
		case "a128":
			if !f.AudioOnly() || f.Ext != "m4a" {
				t.Fatalf("a128 format wrong: %+v", f)
			}
		}
	}
	// 1200000 bits per second times 10 seconds over 8 = 1500000
	for _, f := range v.Formats {
		if f.FormatID == "v720" && f.Filesize != 1500000 {
			t.Fatalf("bandwidth-derived size estimate wrong: %d", f.Filesize)
		}
	}
}

func TestExtractDASHDynamicRefused(t *testing.T) {
	dynamic := strings.Replace(testMPD, `type="static"`, `type="dynamic"`, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(dynamic))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client()}
	_, err := e.Extract(context.Background(), srv.URL+"/live.mpd")
	if err == nil || !strings.Contains(err.Error(), "dynamic") {
		t.Fatalf("dynamic MPD must be refused: %v", err)
	}
}
