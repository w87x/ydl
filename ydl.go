// Package ydl is the library face of the downloader: the same engine
// the ydl command drives, importable from other programs without
// shelling out to anything. Atlas embeds it for its media tools; the
// CLI in cmd/ydl is a thin consumer of this package, which keeps the
// library honest — anything the command line can do, a library user
// can do through the same calls.
//
// The public types are deliberate mirrors of the internal extract
// model, because internal packages cannot be imported across modules;
// anything the model grows, this surface copies by hand.
package ydl

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"github.com/w87x/ydl/internal/dailymotion"
	"github.com/w87x/ydl/internal/dash"
	"github.com/w87x/ydl/internal/download"
	"github.com/w87x/ydl/internal/extract"
	"github.com/w87x/ydl/internal/generic"
	"github.com/w87x/ydl/internal/hls"
	"github.com/w87x/ydl/internal/mp4"
	"github.com/w87x/ydl/internal/rutube"
	"github.com/w87x/ydl/internal/vimeo"
	"github.com/w87x/ydl/internal/vk"
	"github.com/w87x/ydl/internal/youtube"
)

// Version is the release the library reports.
const Version = "0.4.0"

// Format is one downloadable rendition of a video.
type Format struct {
	FormatID string
	Ext      string
	Height   int
	FPS      int
	Filesize int64
	VCodec   string
	ACodec   string
	Note     string
}

// Muxed reports whether the format carries both picture and sound in
// one file.
func (f Format) Muxed() bool { return f.VCodec != "" && f.ACodec != "" }

// AudioOnly reports whether the format carries sound without picture.
func (f Format) AudioOnly() bool { return f.VCodec == "" && f.ACodec != "" }

// VideoOnly reports whether the format carries picture without sound.
func (f Format) VideoOnly() bool { return f.ACodec == "" && f.VCodec != "" }

// Video is the condensed metadata for one media item, plus its formats.
type Video struct {
	ID          string
	Title       string
	Uploader    string
	Description string
	DurationSec int64
	WebpageURL  string
	IsLive      bool
	Subtitles   []string
	Formats     []Format
}

// Options shape a download: the same knobs the CLI flags set.
type Options struct {
	// Quality caps video height in pixels (0 = no cap).
	Quality int
	// AudioOnly picks a sound-only format when the site offers one.
	AudioOnly bool
	// FormatID downloads exactly this format id.
	FormatID string
	// Out is an output directory or file name; empty means the working
	// directory and a name derived from the title.
	Out string
	// Concurrent is the segment download worker count (0 = 4).
	Concurrent int
	// Client overrides the HTTP client for engine transfers (proxies are
	// honored from the environment by default).
	Client *http.Client
}

// Progress observes a transfer: done bytes against total, total 0 when
// the server never said.
type Progress func(done, total int64)

// Result reports what landed on disk.
type Result struct {
	Files   []string
	Remuxed bool
}

// PlaylistEntry is one item of a site playlist.
type PlaylistEntry struct {
	ID    string
	Title string
	URL   string
}

// Supported reports whether any extractor claims the URL.
func Supported(rawURL string) bool {
	ensureRegistry()
	return extract.Find(rawURL) != nil
}

// Probe fetches metadata and the format list without downloading.
func Probe(ctx context.Context, rawURL string) (*Video, error) {
	ensureRegistry()
	e := extract.Find(rawURL)
	if e == nil {
		return nil, noExtractor(rawURL)
	}
	v, err := e.Extract(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return publicVideo(v), nil
}

// Playlist walks a playlist URL into its entries, in playlist order.
func Playlist(ctx context.Context, rawURL string) ([]PlaylistEntry, error) {
	ensureRegistry()
	e := extract.Find(rawURL)
	if e == nil {
		return nil, noExtractor(rawURL)
	}
	pe, ok := e.(extract.PlaylistExtractor)
	if !ok {
		return nil, fmt.Errorf("the extractor for %s cannot walk playlists", rawURL)
	}
	entries, err := pe.Playlist(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	out := make([]PlaylistEntry, len(entries))
	for i, ent := range entries {
		out[i] = PlaylistEntry{ID: ent.ID, Title: ent.Title, URL: ent.URL}
	}
	return out, nil
}

// Download resolves the URL, picks a format per the options and saves
// it. Adaptive video+audio pairs land as two files when they cannot be
// merged natively, or one remuxed MP4 when both tracks are fragmented
// MP4 — the Result says which.
func Download(ctx context.Context, rawURL string, opt Options, progress Progress) (*Result, error) {
	ensureRegistry()
	e := extract.Find(rawURL)
	if e == nil {
		return nil, noExtractor(rawURL)
	}
	v, err := e.Extract(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	picked, err := extract.Pick(v.Formats, extract.Request{
		QualityCap: opt.Quality,
		AudioOnly:  opt.AudioOnly,
		FormatID:   opt.FormatID,
	})
	if err != nil {
		return nil, err
	}
	client := opt.Client
	if client == nil {
		client = defaultClient()
	}
	workers := opt.Concurrent
	if workers < 1 {
		workers = 4
	}
	if len(picked) == 2 {
		return downloadPair(ctx, client, workers, opt, v, picked, progress)
	}
	dest := outputPath(opt.Out, v, picked[0], false, 0)
	if err := saveFormat(ctx, client, workers, opt.Quality, picked[0], dest, progress); err != nil {
		return nil, err
	}
	return &Result{Files: []string{dest}}, nil
}

// noExtractor is the one refusal message every entry point shares.
func noExtractor(rawURL string) error {
	return fmt.Errorf("no extractor for %s — ydl %s supports youtube, dailymotion, rutube, vimeo, vk video and direct media or manifest URLs", rawURL, Version)
}

// ── registry ──

var (
	registryOnce sync.Once
	sharedClient *http.Client
)

// ensureRegistry fills the extractor registry once, most-specific
// first: youtube, dailymotion, rutube, vimeo and vk before generic,
// because generic claims any URL ending in a media extension. The shared
// client honors proxy environment variables — corporate networks and
// sandboxes route through proxies, and honoring http_proxy/https_proxy
// is table stakes for a downloader.
func ensureRegistry() {
	registryOnce.Do(func() {
		sharedClient = defaultClient()
		ye := youtube.New()
		ye.Client = sharedClient
		de := dailymotion.New()
		de.Client = sharedClient
		re := rutube.New()
		re.Client = sharedClient
		ve := vimeo.New()
		ve.Client = sharedClient
		ke := vk.New()
		ke.Client = sharedClient
		ge := generic.New()
		ge.Client = sharedClient
		extract.Register(ye)
		extract.Register(de)
		extract.Register(re)
		extract.Register(ve)
		extract.Register(ke)
		extract.Register(ge)
	})
}

// defaultClient honors proxy environment variables.
func defaultClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:       http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{}).DialContext,
		},
	}
}

// publicVideo maps the internal model onto the public one.
func publicVideo(v *extract.Video) *Video {
	if v == nil {
		return nil
	}
	out := &Video{
		ID:          v.ID,
		Title:       v.Title,
		Uploader:    v.Uploader,
		Description: v.Description,
		DurationSec: v.DurationSec,
		WebpageURL:  v.WebpageURL,
		IsLive:      v.IsLive,
		Subtitles:   v.Subtitles,
	}
	for _, f := range v.Formats {
		out.Formats = append(out.Formats, Format{
			FormatID: f.FormatID,
			Ext:      f.Ext,
			Height:   f.Height,
			FPS:      f.FPS,
			Filesize: f.Filesize,
			VCodec:   f.VCodec,
			ACodec:   f.ACodec,
			Note:     f.Note,
		})
	}
	return out
}

// ── download orchestration ──

// downloadPair handles an adaptive video+audio selection. Both tracks
// land on disk first; if both turn out to be fragmented MP4 — the shape
// DASH representations almost always ship — the native remuxer merges
// them into one .mp4. Anything else (HLS MPEG-TS, WebM, progressive
// MP4) keeps the honest two-file output, because concatenating those
// produces broken files and two files beat a broken one.
func downloadPair(ctx context.Context, client *http.Client, workers int, opt Options, v *extract.Video, picked []extract.Format, progress Progress) (*Result, error) {
	paths := make([]string, len(picked))
	for i, f := range picked {
		dest := outputPath(opt.Out, v, f, true, i)
		if err := saveFormat(ctx, client, workers, opt.Quality, f, dest, progress); err != nil {
			return nil, err
		}
		paths[i] = dest
	}

	if mp4.Muxable(paths[0]) && mp4.Muxable(paths[1]) {
		out := outputPath(opt.Out, v, picked[0], false, 0)
		out = strings.TrimSuffix(out, filepath.Ext(out)) + ".mp4"
		if err := mp4.Mux(paths[0], paths[1], out); err != nil {
			// the merge refused — the two track files are still good
			return &Result{Files: paths}, nil
		}
		for _, p := range paths {
			os.Remove(p)
		}
		return &Result{Files: []string{out}, Remuxed: true}, nil
	}
	return &Result{Files: paths}, nil
}

// saveFormat dispatches on the protocol the format carries and creates
// the output directory when it does not exist yet — a --out directory
// that is missing is a request, not an error.
func saveFormat(ctx context.Context, client *http.Client, workers, quality int, f extract.Format, dest string, progress Progress) error {
	if dir := filepath.Dir(dest); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	p := download.Progress(progress)
	switch f.Protocol {
	case extract.ProtocolHLS:
		d := &hls.Downloader{Client: client, Workers: workers}
		return d.Download(ctx, f.URL, dest, quality, p)
	case extract.ProtocolDash:
		d := &dash.Downloader{Client: client, Workers: workers}
		return d.Download(ctx, f.URL, f.FormatID, dest, p)
	default:
		return download.Download(ctx, client, f.URL, dest, p)
	}
}

// outputPath decides where a format lands. The default name is the
// sanitized title plus the format extension; out overrides with a
// directory or a full file name. Adaptive pairs get .video/.audio
// suffixes because two files cannot share one name.
func outputPath(out string, v *extract.Video, f extract.Format, pair bool, part int) string {
	base := sanitizeTitle(v)
	var name string
	switch {
	case out == "":
		name = base + "." + f.Ext
	case isDirectory(out):
		name = filepath.Join(out, base+"."+f.Ext)
	default:
		name = out
	}
	if pair {
		ext := filepath.Ext(name)
		stem := strings.TrimSuffix(name, ext)
		label := "video"
		if part == 1 {
			label = "audio"
		}
		name = stem + "." + label + ext
	}
	return name
}

func isDirectory(path string) bool {
	if strings.HasSuffix(path, string(os.PathSeparator)) || strings.HasSuffix(path, "/") {
		return true
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// sanitizeTitle keeps the characters filesystems tolerate and caps the
// length, because video titles run long and name limits are real.
func sanitizeTitle(v *extract.Video) string {
	s := v.Title
	if s == "" {
		s = v.ID
	}
	if s == "" {
		s = "video"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r),
			r == ' ', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	s = strings.TrimSpace(b.String())
	// the cap is in runes, not bytes: slicing a UTF-8 string by bytes
	// can cut a rune in half and leave an invalid name. Video titles in
	// Cyrillic or CJK make this concrete — every byte of их букв counts.
	if rs := []rune(s); len(rs) > 80 {
		s = string(rs[:80])
	}
	if s == "" {
		s = "video"
	}
	return s
}
