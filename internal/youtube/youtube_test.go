package youtube

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/w87x/ydl/internal/extract"
)

// All YouTube tests run against the canned player response in testdata.
// The InnerTube contract is stable enough to pin, and tests that need the
// network are not tests — they are outages waiting to happen.

func fixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "player.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParsePlayerResponse(t *testing.T) {
	v, err := parsePlayerResponse(fixture(t), "jNQXAC9IVRw", "https://www.youtube.com/watch?v=jNQXAC9IVRw")
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != "jNQXAC9IVRw" || v.Title != "Me at the zoo" || v.Uploader != "jawed" {
		t.Fatalf("metadata mismatch: %+v", v)
	}
	if v.DurationSec != 19 {
		t.Fatalf("want duration 19, got %d", v.DurationSec)
	}
	if v.IsLive {
		t.Fatal("fixture is not live content")
	}
	if len(v.Formats) != 4 {
		t.Fatalf("want 4 usable formats (muxed 18, video 137, audio 140, audio 251), got %d", len(v.Formats))
	}
	// the caption catalog carries en twice (asr plus human) and de, fr;
	// the language list dedupes in order
	want := []string{"en", "de", "fr"}
	if len(v.Subtitles) != len(want) {
		t.Fatalf("want subtitle languages %v, got %v", want, v.Subtitles)
	}
	for i := range want {
		if v.Subtitles[i] != want[i] {
			t.Fatalf("subtitle language %d is %s, want %s", i, v.Subtitles[i], want[i])
		}
	}
}

func findFormat(t *testing.T, v *extract.Video, id string) extract.Format {
	t.Helper()
	for _, f := range v.Formats {
		if f.FormatID == id {
			return f
		}
	}
	t.Fatalf("format %s not found", id)
	return extract.Format{}
}

func TestItagTableMapping(t *testing.T) {
	v, err := parsePlayerResponse(fixture(t), "jNQXAC9IVRw", "https://youtu.be/jNQXAC9IVRw")
	if err != nil {
		t.Fatal(err)
	}

	muxed := findFormat(t, v, "18")
	if muxed.Ext != "mp4" || muxed.Height != 360 || !muxed.Muxed() {
		t.Fatalf("itag 18 must map to muxed mp4 360p: %+v", muxed)
	}
	if muxed.Filesize != 10520417 {
		t.Fatalf("contentLength must land in Filesize: %d", muxed.Filesize)
	}

	video := findFormat(t, v, "137")
	if video.Ext != "mp4" || video.Height != 1080 || !video.VideoOnly() {
		t.Fatalf("itag 137 must map to video-only mp4 1080p: %+v", video)
	}
	if video.VCodec != "avc1.640028" {
		t.Fatalf("vcodec from mimeType: %q", video.VCodec)
	}

	audio := findFormat(t, v, "140")
	if audio.Ext != "m4a" || !audio.AudioOnly() || audio.ACodec != "mp4a.40.2" {
		t.Fatalf("itag 140 must map to audio-only m4a: %+v", audio)
	}

	// the ciphered 720p rendition must be filtered out entirely
	for _, f := range v.Formats {
		if f.FormatID == "136" {
			t.Fatal("ciphered itag 136 must not appear in the catalog")
		}
	}
}

func TestCipheredDetection(t *testing.T) {
	cases := []struct {
		name string
		sf   streamFormat
		want bool
	}{
		{"plain", streamFormat{URL: "https://cdn.example/v?dur=1"}, false},
		{"no url", streamFormat{Itag: 136}, true},
		{"signatureCipher field", streamFormat{URL: "https://x", SignatureCipher: "s=abc&sp=sig&url=u"}, true},
		{"cipher field", streamFormat{URL: "https://x", Cipher: "s=abc"}, true},
		{"s param", streamFormat{URL: "https://cdn.example/v?s=AOq0QJ8wRQIhAPIsJQeQmQ"}, true},
		{"n param is throttling not ciphering", streamFormat{URL: "https://cdn.example/v?n=QeOq"}, false},
	}
	for _, c := range cases {
		if got := ciphered(c.sf); got != c.want {
			t.Errorf("%s: ciphered = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParseMime(t *testing.T) {
	cases := []struct {
		mime           string
		vcodec, acodec string
	}{
		{`video/mp4; codecs="avc1.640028, mp4a.40.2"`, "avc1.640028", "mp4a.40.2"},
		{`video/webm; codecs="vp9"`, "vp9", ""},
		{`audio/mp4; codecs="mp4a.40.2"`, "", "mp4a.40.2"},
		{`audio/webm; codecs="opus"`, "", "opus"},
	}
	for _, c := range cases {
		var f extract.Format
		parseMime(c.mime, &f)
		if f.VCodec != c.vcodec || f.ACodec != c.acodec {
			t.Errorf("parseMime(%q) = (%q, %q), want (%q, %q)", c.mime, f.VCodec, f.ACodec, c.vcodec, c.acodec)
		}
	}
}

func TestVideoID(t *testing.T) {
	cases := map[string]string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ":          "dQw4w9WgXcQ",
		"https://youtube.com/watch?v=abc12345678":              "abc12345678",
		"https://youtu.be/dQw4w9WgXcQ":                         "dQw4w9WgXcQ",
		"https://youtu.be/dQw4w9WgXcQ?t=42":                    "dQw4w9WgXcQ",
		"https://www.youtube.com/shorts/abcdefghijk":           "abcdefghijk",
		"https://www.youtube.com/embed/abcdefghijk":            "abcdefghijk",
		"https://www.youtube.com/live/abcdefghijk":             "abcdefghijk",
		"https://www.youtube.com/v/abcdefghijk":                "abcdefghijk",
		"https://m.youtube.com/watch?v=abcdefghijk&list=PLxyz": "abcdefghijk",
		"https://www.youtube.com/playlist?list=PLxyz":          "",
		"https://www.youtube.com/feed/subscriptions":           "",
		"https://example.com/watch?v=abcdefghijk":              "",
	}
	for raw, want := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %s: %v", raw, err)
		}
		if got := videoID(u); got != want {
			t.Errorf("videoID(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestSuitable(t *testing.T) {
	e := New()
	yes := []string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://youtu.be/dQw4w9WgXcQ",
		"https://music.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://www.youtube.com/playlist?list=PLxyz",
	}
	no := []string{
		"https://example.com/video.mp4",
		"https://vimeo.com/12345",
		"not a url",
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

func TestExtractThroughStubServer(t *testing.T) {
	data := fixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("InnerTube is a POST API, saw %s", r.Method)
		}
		var req playerRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		if req.VideoID != "jNQXAC9IVRw" {
			t.Errorf("videoId not threaded through: %v", req.VideoID)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client(), Endpoint: srv.URL}
	v, err := e.Extract(context.Background(), "https://www.youtube.com/watch?v=jNQXAC9IVRw")
	if err != nil {
		t.Fatal(err)
	}
	if v.Title != "Me at the zoo" {
		t.Fatalf("unexpected title %q", v.Title)
	}
	// selection end to end: with no muxed cap miss, the muxed 18 wins
	picked, err := extract.Pick(v.Formats, extract.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if len(picked) != 1 || picked[0].FormatID != "18" {
		t.Fatalf("default selection must take muxed 18, got %+v", picked)
	}
}

func TestExtractAllClientsCiphered(t *testing.T) {
	// a response where every rendition carries signatureCipher — the
	// honest dead end no client can route around
	body := `{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"x","title":"T","lengthSeconds":"10"},"streamingData":{"adaptiveFormats":[{"itag":136,"mimeType":"video/mp4","signatureCipher":"s=abc&sp=sig&url=u"}]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client(), Endpoint: srv.URL}
	_, err := e.Extract(context.Background(), "https://www.youtube.com/watch?v=abcdefghijk")
	if err == nil {
		t.Fatal("expected the ciphered dead end to fail")
	}
	if !strings.Contains(err.Error(), "signature deciphering is on the roadmap") {
		t.Fatalf("error must name the roadmap limitation: %v", err)
	}
	if !strings.Contains(err.Error(), "ANDROID") {
		t.Fatalf("error should mention which clients were tried: %v", err)
	}
}

func TestExtractPlayabilityRefused(t *testing.T) {
	body := `{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm your age"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client(), Endpoint: srv.URL}
	_, err := e.Extract(context.Background(), "https://www.youtube.com/watch?v=abcdefghijk")
	if err == nil {
		t.Fatal("playability failures must surface")
	}
}

func TestExtractPlaylistRefusedPolitely(t *testing.T) {
	e := New()
	_, err := e.Extract(context.Background(), "https://www.youtube.com/playlist?list=PLxyz123")
	if err == nil {
		t.Fatal("playlist URLs must be refused without --playlist")
	}
	if !strings.Contains(err.Error(), "playlists are not downloaded by default") {
		t.Fatalf("unhelpful refusal: %v", err)
	}
}
