package main

// CLI tests drive run() end to end against a stub extractor and a local
// httptest file server — the whole flag surface without touching the
// network. The stub registers a stub:// scheme no real extractor claims.

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w87x/ydl/internal/extract"
)

type stubExtractor struct {
	mu      sync.Mutex
	video   *extract.Video
	entries []extract.PlaylistEntry
	byID    map[string]*extract.Video
}

var stubSite = &stubExtractor{}

func (s *stubExtractor) Suitable(rawURL string) bool {
	return strings.HasPrefix(rawURL, "stub://site/")
}

func (s *stubExtractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// watch?v=ID URLs resolve per-entry videos when a playlist test
	// staged them, so playlist runs exercise per-entry behavior
	if u, err := url.Parse(rawURL); err == nil {
		if id := u.Query().Get("v"); id != "" {
			if v, ok := s.byID[id]; ok {
				cp := *v
				return &cp, nil
			}
		}
	}
	v := *s.video
	return &v, nil
}

func (s *stubExtractor) Playlist(ctx context.Context, rawURL string) ([]extract.PlaylistEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]extract.PlaylistEntry(nil), s.entries...), nil
}

var stubOnce sync.Once

func setStubVideo(t *testing.T, v *extract.Video) {
	t.Helper()
	stubOnce.Do(func() { extract.Register(stubSite) })
	stubSite.mu.Lock()
	stubSite.video = v
	stubSite.mu.Unlock()
}

func setStubPlaylist(t *testing.T, entries []extract.PlaylistEntry, byID map[string]*extract.Video) {
	t.Helper()
	stubOnce.Do(func() { extract.Register(stubSite) })
	stubSite.mu.Lock()
	stubSite.entries = entries
	stubSite.byID = byID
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
	if strings.Contains(info, "subtitles:") {
		t.Fatalf("no caption tracks were staged, the line must stay hidden:\n%s", info)
	}

	// with caption languages staged, --info lists them condensed
	subs := []string{"en", "de", "fr", "es", "it", "ja", "ko", "pt", "ru", "zh", "nl", "pl", "tr", "sv"}
	setStubVideo(t, func() *extract.Video {
		v := stubVideo(t, srv)
		v.Subtitles = subs
		return v
	}())
	out.Reset()
	if code := run([]string{"--info", "stub://site/stub123"}, &out, &errb); code != 0 {
		t.Fatalf("info failed: %s", errb.String())
	}
	info = out.String()
	if !strings.Contains(info, "subtitles: en, de, fr, es, it, ja, ko, pt, ru, zh, nl, pl") {
		t.Fatalf("subtitle languages must be listed condensed:\n%s", info)
	}
	if !strings.Contains(info, "+2 more") {
		t.Fatalf("past the cap a +N note must appear:\n%s", info)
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

// Playlist runs: the stub serves a list of entries, some healthy and
// one dead, and the contract is the exit code — zero with failures
// reported when at least one entry landed, one only when everything
// failed.

func stubEntry(id, title string) extract.PlaylistEntry {
	return extract.PlaylistEntry{ID: id, Title: title, URL: "stub://site/watch?v=" + id}
}

func stubEntryVideo(id, title, mediaURL string) *extract.Video {
	return &extract.Video{
		ID:    id,
		Title: title,
		Formats: []extract.Format{
			{FormatID: "18", Ext: "mp4", URL: mediaURL, Height: 360, VCodec: "avc1", ACodec: "mp4a", Protocol: extract.ProtocolHTTP},
		},
	}
}

func TestRunPlaylistList(t *testing.T) {
	entries := make([]extract.PlaylistEntry, 55)
	for i := range entries {
		entries[i] = stubEntry(fmt.Sprintf("id%02d", i), fmt.Sprintf("Entry %02d", i))
	}
	setStubPlaylist(t, entries, nil)

	var out, errb bytes.Buffer
	if code := run([]string{"--playlist", "--list", "stub://site/list?n=55"}, &out, &errb); code != 0 {
		t.Fatalf("playlist list failed: %s", errb.String())
	}
	listed := out.String()
	if !strings.Contains(listed, "id00") || !strings.Contains(listed, "Entry 00") {
		t.Fatalf("entries must be listed with id and title:\n%s", listed)
	}
	if !strings.Contains(listed, "+5 more") {
		t.Fatalf("the listing must cap at 50 with a +N note:\n%s", listed)
	}
	if strings.Contains(listed, "id54") {
		t.Fatalf("entries past the cap must not be printed:\n%s", listed)
	}
}

func TestRunPlaylistDownloadsEveryEntry(t *testing.T) {
	srv := newFileServer(t)
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer dead.Close()

	entries := []extract.PlaylistEntry{stubEntry("v1", "One"), stubEntry("dead", "Broken"), stubEntry("v2", "Two")}
	byID := map[string]*extract.Video{
		"v1":   stubEntryVideo("v1", "One", srv.URL+"/muxed.mp4"),
		"dead": stubEntryVideo("dead", "Broken", dead.URL+"/gone.mp4"),
		"v2":   stubEntryVideo("v2", "Two", srv.URL+"/muxed.mp4"),
	}
	setStubPlaylist(t, entries, byID)

	dir := t.TempDir()
	var out, errb bytes.Buffer
	if code := run([]string{"--playlist", "--out", dir + "/", "stub://site/list"}, &out, &errb); code != 0 {
		t.Fatalf("a playlist with a partial failure must exit 0: %s", errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "One.mp4")); err != nil {
		t.Fatalf("entry one must land: %v\n%s", err, errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "Two.mp4")); err != nil {
		t.Fatalf("entry two must land: %v", err)
	}
	if !strings.Contains(errb.String(), "1 of 3 entries failed") {
		t.Fatalf("the dead entry must be reported at the end:\n%s", errb.String())
	}
	if !strings.Contains(errb.String(), "[3/3]") {
		t.Fatalf("progress must continue past a failed entry:\n%s", errb.String())
	}
}

func TestRunPlaylistAllEntriesFail(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer dead.Close()

	entries := []extract.PlaylistEntry{stubEntry("d1", "Dead One"), stubEntry("d2", "Dead Two")}
	byID := map[string]*extract.Video{
		"d1": stubEntryVideo("d1", "Dead One", dead.URL+"/gone.mp4"),
		"d2": stubEntryVideo("d2", "Dead Two", dead.URL+"/gone.mp4"),
	}
	setStubPlaylist(t, entries, byID)

	dir := t.TempDir()
	var out, errb bytes.Buffer
	if code := run([]string{"--playlist", "--out", dir + "/", "stub://site/list"}, &out, &errb); code != 1 {
		t.Fatalf("a fully dead playlist must exit 1, got %d:\n%s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "every entry of the playlist failed") {
		t.Fatalf("the total failure must say so:\n%s", errb.String())
	}
}

func TestRunPlaylistRefusesNonPlaylistExtractor(t *testing.T) {
	// a URL the generic extractor claims, but which nothing can walk
	var out, errb bytes.Buffer
	code := run([]string{"--playlist", "https://cdn.example/files/podcast.mp3"}, &out, &errb)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d", code)
	}
	if !strings.Contains(errb.String(), "cannot walk playlists") {
		t.Fatalf("unhelpful refusal:\n%s", errb.String())
	}
}
