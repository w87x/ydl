package vk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/w87x/ydl/internal/extract"
)

// The tests stub the payload endpoint with httptest. The fixture bodies
// are built in UTF-8 and re-encoded to windows-1251 before serving,
// because the real endpoint answers in that charset and the decoder is
// exactly the code under test — an ASCII fixture would silently skip it.

func TestSuitable(t *testing.T) {
	e := New()
	yes := []string{
		"https://vkvideo.ru/video-18403220_456239696",
		"https://vk.com/video205387401_165548505",
		"https://m.vk.com/video-18403220_456239696?list=ln-abc",
		"https://vk.ru/video-18403220_456239696",
		"https://vkvideo.ru/video_ext.php?oid=-77521&id=162222515&hash=87b046504ccd8bfa",
		"https://vk.com/videos-77521?z=video-77521_162222515%2Fclub77521",
		"https://vk.com/feed?z=video-77521_162222515",
	}
	no := []string{
		"https://www.youtube.com/watch?v=abc",
		"https://rutube.ru/video/8bb98f9a4f6f58d8c76d473c9308fadf/",
		"https://vkvideo.ru/videos-77521",           // listing page, not a video
		"https://vkvideo.ru/clip30014565_456240946", // clips are a different content type
		"https://vkvideo.ru/@somechannel",
		"https://vkvideo.ru/video_ext.php?oid=-77521", // embed without an id
		"https://vkvideo.ru/video_ext.php?oid=abc&id=def",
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

// vodFixture is a UTF-8 answer shaped like the real one: direct MP4
// renditions, a caption track, and metadata with Cyrillic text.
const vodFixture = `{"payload":[0,[
 "Трамп отменяет гранты",
 "<div id='video_box_wrap-18403220_456239696'></div>",
 "",
 "<div class='mv_info_wide_column'></div>",
 {"mvData":{"title":"Трамп отменяет гранты","duration":1983,
   "desc":"Описание с <a href=\"/away\">ссылкой</a> и <b>разметкой</b> &#128240;"},
  "player":{"params":[{
    "md_title":"Трамп отменяет гранты",
    "md_author":"Руслан Усачев",
    "duration":1983,
    "live":0,
    "url144":"https://vkvd.example/?type=4",
    "url240":"https://vkvd.example/?type=0",
    "url360":"https://vkvd.example/?type=1",
    "url480":"https://vkvd.example/?type=2",
    "url720":"https://vkvd.example/?type=3",
    "cache1080":"//vkvd.example/?type=5",
    "hls":"https://vkvd.example/video.m3u8",
    "subs":[{"url":"https://vkvd.example/sub.vtt","lang":"ru"}]
  }]}
 }]]}`

const liveFixture = `{"payload":[0,[
 "Прямой эфир",
 "",
 "",
 "",
 {"mvData":{"title":"Прямой эфир","duration":0},
  "player":{"params":[{
    "md_title":"Прямой эфир",
    "md_author":"Канал",
    "duration":0,
    "live":2,
    "hls":"https://vkvd.example/live.m3u8"
  }]}
 }]]}`

// masterPlaylist uses path-only variant URIs, like the real VK master.
const masterPlaylist = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=1381006,RESOLUTION=852x426
/expires/1/type/2/video/144.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=3381660,RESOLUTION=1280x640
/expires/1/type/3/video/360.m3u8
`

func TestExtractVod(t *testing.T) {
	var gotForm string
	var gotXHR, gotReferer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live.m3u8" || r.URL.Path == "/video.m3u8" {
			w.Write([]byte(masterPlaylist))
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		gotForm = r.PostForm.Encode()
		gotXHR = r.Header.Get("X-Requested-With")
		gotReferer = r.Header.Get("Referer")
		w.Write(cp1251Bytes(vodFixture))
	}))
	defer srv.Close()

	e := New()
	e.Client = &http.Client{Transport: &rewriteTransport{base: srv.Client().Transport, target: srv.URL}}

	v, err := e.Extract(context.Background(), "https://vkvideo.ru/video-18403220_456239696")
	if err != nil {
		t.Fatal(err)
	}
	// the call shape: act=show, al=1, the video id — and the AJAX headers
	// the endpoint requires
	if gotForm != "act=show&al=1&video=-18403220_456239696" {
		t.Fatalf("form wrong: %s", gotForm)
	}
	if gotXHR != "XMLHttpRequest" || gotReferer == "" {
		t.Fatalf("endpoint requires AJAX headers, got %q %q", gotXHR, gotReferer)
	}
	// metadata came through the cp1251 decode
	if v.Title != "Трамп отменяет гранты" || v.Uploader != "Руслан Усачев" {
		t.Fatalf("cp1251 decode failed: %+v", v)
	}
	if v.DurationSec != 1983 || v.IsLive {
		t.Fatalf("metadata wrong: %+v", v)
	}
	// the description is HTML in the answer; text is what the model wants,
	// entities included
	if v.Description != "Описание с ссылкой и разметкой 📰" {
		t.Fatalf("description not stripped: %q", v.Description)
	}
	// six direct renditions: five url{h} keys plus one cache{h}; the
	// cache key must gain its https: and no HLS formats ride along
	byID := map[string]extract.Format{}
	for _, f := range v.Formats {
		byID[f.FormatID] = f
	}
	if len(v.Formats) != 6 {
		t.Fatalf("want 6 formats, got %d: %+v", len(v.Formats), v.Formats)
	}
	if f := byID["mp4-144"]; f.Height != 144 || f.Protocol != extract.ProtocolHTTP || !f.Muxed() || f.Ext != "mp4" {
		t.Fatalf("144 format wrong: %+v", f)
	}
	if f := byID["mp4-1080"]; f.URL != "https://vkvd.example/?type=5" {
		t.Fatalf("protocol-relative URL must become https: %+v", f)
	}
	if len(v.Subtitles) != 1 || v.Subtitles[0] != "ru" {
		t.Fatalf("subs wrong: %v", v.Subtitles)
	}
}

func TestExtractLiveUsesHLSMaster(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Write([]byte(masterPlaylist))
			return
		}
		w.Write(cp1251Bytes(liveFixture))
	}))
	defer srv.Close()

	e := New()
	e.Client = &http.Client{Transport: &rewriteTransport{base: srv.Client().Transport, target: srv.URL}}

	v, err := e.Extract(context.Background(), "https://vkvideo.ru/video-18403220_456239696")
	if err != nil {
		t.Fatal(err)
	}
	if !v.IsLive {
		t.Fatal("live=2 must mark the video live")
	}
	if len(v.Formats) != 2 {
		t.Fatalf("want 2 HLS formats, got %d: %+v", len(v.Formats), v.Formats)
	}
	// VK writes variant URIs as absolute paths; they must resolve
	// against the master URL into fetchable absolute links
	f := v.Formats[0]
	if f.Protocol != extract.ProtocolHLS || f.Height != 426 {
		t.Fatalf("hls format wrong: %+v", f)
	}
	if !strings.HasPrefix(f.URL, "http") || !strings.HasSuffix(f.URL, "/video/144.m3u8") {
		t.Fatalf("relative variant URIs must resolve against the master: %q", f.URL)
	}
}

func TestExtractRefusals(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"login required", `{"payload":["3",["",[]]]}`},
		{"site message", `{"payload":["8",["<!>Видео временно недоступно<!>"]]}`},
		{"no player", `{"payload":[0,["t","h","j","h2",{}]]}`},
		{"no streams", `{"payload":[0,["t","","","",{"player":{"params":[{"md_title":"Empty"}]}}]]}`},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(c.body))
		}))
		e := New()
		e.Client = &http.Client{Transport: &rewriteTransport{base: srv.Client().Transport, target: srv.URL}}
		if _, err := e.Extract(context.Background(), "https://vkvideo.ru/video-18403220_456239696"); err == nil {
			t.Fatalf("%s: must refuse with an explanation", c.name)
		}
		srv.Close()
	}
}

// cp1251Bytes re-encodes a UTF-8 fixture as windows-1251 using the
// inverse of the decoder table, so the bytes on the wire match what the
// real endpoint sends.
func cp1251Bytes(s string) []byte {
	rev := map[rune]byte{}
	for i, r := range cp1251 {
		if r != 0 {
			rev[r] = byte(i + 0x80)
		}
	}
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if r < 0x80 {
			out = append(out, byte(r))
			continue
		}
		b, ok := rev[r]
		if !ok {
			panic("fixture rune not in cp1251: " + string(r))
		}
		out = append(out, b)
	}
	return out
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
