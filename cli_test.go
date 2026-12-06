package main

// CLI tests drive run() end to end against a stub extractor and a local
// httptest file server — the whole flag surface without touching the
// network. The stub registers a stub:// scheme no real extractor claims.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w87x/ydl/internal/extract"
)

type stubExtractor struct {
	mu    sync.Mutex
	video *extract.Video
}

var stubSite = &stubExtractor{}

func (s *stubExtractor) Suitable(rawURL string) bool {
	return strings.HasPrefix(rawURL, "stub://site/")
}

func (s *stubExtractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := *s.video
	return &v, nil
}

var stubOnce sync.Once

func setStubVideo(t *testing.T, v *extract.Video) {
	t.Helper()
	stubOnce.Do(func() { extract.Register(stubSite) })
	stubSite.mu.Lock()
	stubSite.video = v
	stubSite.mu.Unlock()
}

func stubVideo(t *testing.T, fileSrv *httptest.Server) *extract.Video {
	t.Helper()
	return &extract.Video{
		ID:          "stub123",
		Title:       "Stub Video Title",
		Uploader:    "stubauthor",
		DurationSec: 213,
		WebpageURL:  "stub://site/stub123",
		Description: "A stub description for tests.",
		Formats: []extract.Format{
			{
				FormatID: "18", Ext: "mp4", URL: fileSrv.URL + "/muxed.mp4",
				Height: 360, Filesize: 1024, VCodec: "avc1", ACodec: "mp4a",
				Protocol: extract.ProtocolHTTP, Note: "360p muxed",
			},
			{
				FormatID: "140", Ext: "m4a", URL: fileSrv.URL + "/audio.m4a",
				Filesize: 2048, ACodec: "mp4a",
				Protocol: extract.ProtocolHTTP, Note: "audio",
			},
		},
	}
}

func newFileServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/muxed.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("muxed!"), 100))
	})
	mux.HandleFunc("/audio.m4a", func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("audio!"), 100))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestRunVersionAndUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"--version"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "ydl "+version) {
		t.Fatalf("version flag: code=%d out=%q", code, out.String())
	}

	out.Reset()
	if code := run([]string{}, &out, &errb); code != 2 {
		t.Fatalf("no URLs must be a usage error, got %d", code)
	}
	out.Reset()
	if code := run([]string{"--list", "--info", "stub://site/x"}, &out, &errb); code != 2 {
		t.Fatalf("list+info must be refused, got %d", code)
	}
	out.Reset()
	if code := run([]string{"--concurrent", "0", "stub://site/x"}, &out, &errb); code != 2 {
		t.Fatalf("bad concurrency must be refused, got %d", code)
	}
}

func TestRunListAndInfo(t *testing.T) {
	srv := newFileServer(t)
	setStubVideo(t, stubVideo(t, srv))

	var out, errb bytes.Buffer
	if code := run([]string{"--list", "stub://site/stub123"}, &out, &errb); code != 0 {
		t.Fatalf("list failed: %s", errb.String())
	}
	listed := out.String()
	if !strings.Contains(listed, "18") || !strings.Contains(listed, "140") || !strings.Contains(listed, "360p") {
		t.Fatalf("format table incomplete:\n%s", listed)
	}
	if !strings.Contains(listed, "audio") {
		t.Fatalf("audio-only formats must be labeled:\n%s", listed)
	}

	out.Reset()
	if code := run([]string{"--info", "stub://site/stub123"}, &out, &errb); code != 0 {
		t.Fatalf("info failed: %s", errb.String())
	}
	info := out.String()
	for _, want := range []string{"Stub Video Title", "stubauthor", "3m33s", "stub123"} {
		if !strings.Contains(info, want) {
			t.Fatalf("info block missing %q:\n%s", want, info)
		}
	}
}

func TestRunDownloadDefault(t *testing.T) {
	srv := newFileServer(t)
	setStubVideo(t, stubVideo(t, srv))

	dir := t.TempDir()
	var out, errb bytes.Buffer
	code := run([]string{"--out", dir + "/", "stub://site/stub123"}, &out, &errb)
	if code != 0 {
		t.Fatalf("download failed: %s", errb.String())
	}
	// muxed format 18 wins: one file, named after the title
	dest := filepath.Join(dir, "Stub Video Title.mp4")
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("expected the muxed file: %v\nstderr: %s", err, errb.String())
	}
	if len(data) != 600 {
		t.Fatalf("file size wrong: %d", len(data))
	}
	if !strings.Contains(errb.String(), "saved: "+dest) {
		t.Fatalf("saved line missing:\n%s", errb.String())
	}
}

func TestRunDownloadAudioOnly(t *testing.T) {
	srv := newFileServer(t)
	setStubVideo(t, stubVideo(t, srv))

	dir := t.TempDir()
	var out, errb bytes.Buffer
	code := run([]string{"--audio", "--out", dir + "/", "stub://site/stub123"}, &out, &errb)
	if code != 0 {
		t.Fatalf("audio download failed: %s", errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "Stub Video Title.m4a")); err != nil {
		t.Fatalf("expected the audio file: %v", err)
	}
	if strings.Contains(errb.String(), "separate files") {
		t.Fatal("audio-only downloads must not print the pair note")
	}
}

func TestRunDownloadExplicitFormat(t *testing.T) {
	srv := newFileServer(t)
	setStubVideo(t, stubVideo(t, srv))

	dir := t.TempDir()
	var out, errb bytes.Buffer
	code := run([]string{"--format", "140", "--out", dir + "/", "stub://site/stub123"}, &out, &errb)
	if code != 0 {
		t.Fatalf("explicit format failed: %s", errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "Stub Video Title.m4a")); err != nil {
		t.Fatalf("expected the picked format on disk: %v", err)
	}
}

func TestRunDownloadCreatesOutDirectory(t *testing.T) {
	srv := newFileServer(t)
	setStubVideo(t, stubVideo(t, srv))

	dir := filepath.Join(t.TempDir(), "nested", "does", "not", "exist")
	var out, errb bytes.Buffer
	code := run([]string{"--out", dir + string(os.PathSeparator), "stub://site/stub123"}, &out, &errb)
	if code != 0 {
		t.Fatalf("download into a fresh directory failed: %s", errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "Stub Video Title.mp4")); err != nil {
		t.Fatalf("expected the file in the created directory: %v", err)
	}
}

func TestRunDownloadFailure(t *testing.T) {
	// a dead URL must exit non-zero and say something useful
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer dead.Close()
	setStubVideo(t, &extract.Video{
		ID:    "dead1",
		Title: "Dead File",
		Formats: []extract.Format{
			{FormatID: "18", Ext: "mp4", URL: dead.URL + "/gone.mp4", VCodec: "avc1", ACodec: "mp4a", Protocol: extract.ProtocolHTTP},
		},
	})

	dir := t.TempDir()
	var out, errb bytes.Buffer
	code := run([]string{"--out", dir + "/", "stub://site/dead1"}, &out, &errb)
	if code == 0 {
		t.Fatal("a dead download must exit non-zero")
	}
	if !strings.Contains(errb.String(), "ydl:") {
		t.Fatalf("error output must be prefixed:\n%s", errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "Dead File.mp4")); !os.IsNotExist(err) {
		t.Fatal("a failed download must not leave a finished file")
	}
}

func TestRunUnknownURL(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"https://unsupported.example/watch/1"}, &out, &errb)
	if code != 1 {
		t.Fatalf("unsupported sites must exit 1, got %d", code)
	}
	if !strings.Contains(errb.String(), "no extractor") {
		t.Fatalf("error must explain the gap:\n%s", errb.String())
	}
}

func TestOutputPath(t *testing.T) {
	v := &extract.Video{ID: "abc", Title: "My Video: Fun!!"}
	f := extract.Format{Ext: "mp4"}

	// punctuation the filesystem would choke on must be sanitized
	if got := outputPath(options{}, v, f, false, 0); got != "My Video_ Fun__.mp4" {
		t.Fatalf("default path: %q", got)
	}
	dir := t.TempDir()
	if got := outputPath(options{Out: dir + string(os.PathSeparator)}, v, f, false, 0); got != filepath.Join(dir, "My Video_ Fun__.mp4") {
		t.Fatalf("dir path: %q", got)
	}
	if got := outputPath(options{Out: "/tmp/opencode/custom.mp4"}, v, f, false, 0); got != "/tmp/opencode/custom.mp4" {
		t.Fatalf("explicit path: %q", got)
	}
	pairVideo := outputPath(options{Out: dir + string(os.PathSeparator)}, v, f, true, 0)
	pairAudio := outputPath(options{Out: dir + string(os.PathSeparator)}, v, f, true, 1)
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
}

func TestTrackerLine(t *testing.T) {
	var buf bytes.Buffer
	tr := newTracker(&buf)
	// a fixed elapsed time makes the speed deterministic
	tr.start = time.Now().Add(-4 * time.Second)
	tr.update(5<<20, 10<<20)
	line := buf.String()
	if !strings.Contains(line, "50.0%") {
		t.Fatalf("percent missing: %q", line)
	}
	if !strings.Contains(line, "ETA") {
		t.Fatalf("ETA missing: %q", line)
	}

	// a shorter repaint must pad over the previous tail, otherwise the
	// ghost of the longer line lingers at the right edge
	buf.Reset()
	tr.update(0, 10<<20) // speed 0: the short "0.0%" form
	second := buf.String()
	if !strings.HasPrefix(second, "\r0.0%") {
		t.Fatalf("short repaint wrong: %q", second)
	}
	if len(second) < len(line) {
		t.Fatalf("short repaint must pad to at least the previous length: %d < %d", len(second), len(line))
	}

	buf.Reset()
	tr.finish()
	if buf.String() != "\n" {
		t.Fatal("finish must emit exactly one newline")
	}
}

func TestTrackerUnknownTotal(t *testing.T) {
	var buf bytes.Buffer
	tr := newTracker(&buf)
	tr.start = time.Now().Add(-2 * time.Second)
	tr.update(1<<20, 0)
	if !strings.Contains(buf.String(), "MiB") {
		t.Fatalf("unknown totals must show bytes, not a fake percent: %q", buf.String())
	}
}

func TestHumanHelpers(t *testing.T) {
	if humanBytes(512) != "512B" || humanBytes(2048) != "2.0KiB" || humanBytes(5<<20) != "5.0MiB" {
		t.Fatal("humanBytes is wrong")
	}
	if humanDuration(213) != "3m33s" || humanDuration(3723) != "1h02m03s" || humanDuration(42) != "42s" {
		t.Fatal("humanDuration is wrong")
	}
	if humanClock(72) != "01:12" || humanClock(3723) != "1:02:03" {
		t.Fatal("humanClock is wrong")
	}
}

// The remux tests use the committed fMP4 fixtures in testdata — two
// tiny hand-built fragmented MP4 streams — plus plain junk bytes for
// the not-fragmented case. The full structural verification of muxed
// output lives in internal/mp4; here the contract is the CLI behavior:
// one file when both tracks are fMP4, two honest files otherwise.

func newPairServer(t *testing.T, videoURL, audioURL string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(videoURL, func(w http.ResponseWriter, r *http.Request) {
		w.Write(mustFixture(t, "fmp4-video.mp4"))
	})
	mux.HandleFunc(audioURL, func(w http.ResponseWriter, r *http.Request) {
		w.Write(mustFixture(t, "fmp4-audio.m4a"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func mustFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRunPairRemuxesFragmentedMP4(t *testing.T) {
	srv := newPairServer(t, "/video.fmp4", "/audio.fmp4")
	// no muxed format: selection pairs the video-only and audio-only
	// renditions, which is the shape the remuxer exists for
	setStubVideo(t, &extract.Video{
		ID:    "pair1",
		Title: "Pair Remux Video",
		Formats: []extract.Format{
			{FormatID: "137", Ext: "mp4", URL: srv.URL + "/video.fmp4", Height: 1080, VCodec: "avc1", Protocol: extract.ProtocolHTTP},
			{FormatID: "140", Ext: "m4a", URL: srv.URL + "/audio.fmp4", ACodec: "mp4a", Protocol: extract.ProtocolHTTP},
		},
	})

	dir := t.TempDir()
	var out, errb bytes.Buffer
	if code := run([]string{"--out", dir + "/", "stub://site/pair1"}, &out, &errb); code != 0 {
		t.Fatalf("pair download failed: %s", errb.String())
	}
	merged := filepath.Join(dir, "Pair Remux Video.mp4")
	data, err := os.ReadFile(merged)
	if err != nil {
		t.Fatalf("expected one merged file: %v\nstderr: %s", err, errb.String())
	}
	if len(data) < 8 || string(data[4:8]) != "ftyp" {
		t.Fatal("merged file must open with an ftyp box")
	}
	for _, suffix := range []string{".video.mp4", ".audio.m4a"} {
		if _, err := os.Stat(filepath.Join(dir, "Pair Remux Video"+suffix)); !os.IsNotExist(err) {
			t.Fatalf("track file %s must be removed after the merge", suffix)
		}
	}
	if !strings.Contains(errb.String(), "remuxed") {
		t.Fatalf("the merge must say so:\n%s", errb.String())
	}
}

func TestRunPairKeepsTwoFilesWhenNotFragmented(t *testing.T) {
	srv := newFileServer(t) // serves plain bytes, not fMP4
	setStubVideo(t, &extract.Video{
		ID:    "pair2",
		Title: "Pair Plain Video",
		Formats: []extract.Format{
			{FormatID: "137", Ext: "mp4", URL: srv.URL + "/muxed.mp4", Height: 1080, VCodec: "avc1", Protocol: extract.ProtocolHTTP},
			{FormatID: "140", Ext: "m4a", URL: srv.URL + "/audio.m4a", ACodec: "mp4a", Protocol: extract.ProtocolHTTP},
		},
	})

	dir := t.TempDir()
	var out, errb bytes.Buffer
	if code := run([]string{"--out", dir + "/", "stub://site/pair2"}, &out, &errb); code != 0 {
		t.Fatalf("pair download failed: %s", errb.String())
	}
	// not fragmented MP4: the honest two-file output with the note
	if _, err := os.Stat(filepath.Join(dir, "Pair Plain Video.video.mp4")); err != nil {
		t.Fatalf("expected the video track file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Pair Plain Video.audio.m4a")); err != nil {
		t.Fatalf("expected the audio track file: %v", err)
	}
	if !strings.Contains(errb.String(), "separate files") {
		t.Fatalf("the two-file note must appear:\n%s", errb.String())
	}
}
