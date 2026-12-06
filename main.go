package main

// main.go: the CLI. Flags only, no subcommands — every ydl invocation is
// the same verb (fetch this URL) with different adverbs. The registry is
// populated most-specific first: youtube and dailymotion before generic,
// because generic claims anything ending in .mp4.

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/w87x/ydl/internal/dailymotion"
	"github.com/w87x/ydl/internal/dash"
	"github.com/w87x/ydl/internal/download"
	"github.com/w87x/ydl/internal/extract"
	"github.com/w87x/ydl/internal/generic"
	"github.com/w87x/ydl/internal/hls"
	"github.com/w87x/ydl/internal/mp4"
	"github.com/w87x/ydl/internal/youtube"
)

const version = "0.1.0"

const usage = `ydl — a native Go media downloader

usage:
  ydl [flags] URL [URL...]

flags:
  --quality N      cap video height in pixels (e.g. 720)
  --audio          download audio only
  --list, -l       print the format table instead of downloading
  --info           print metadata instead of downloading
  --format ID      download exactly this format id
  --out PATH       output directory or file name
  --concurrent N   segment download workers (default 4)
  --version        print version
  --help           print this help

examples:
  ydl https://www.youtube.com/watch?v=dQw4w9WgXcQ
  ydl --quality 720 --out /tmp/lecture URL
  ydl --audio URL
  ydl --list https://cdn.example/stream.m3u8
  ydl https://example.com/files/podcast.mp3
`

type options struct {
	Quality    int
	Audio      bool
	List       bool
	Info       bool
	Format     string
	Out        string
	Concurrent int
	Version    bool
	Help       bool
	URLs       []string
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, outW, errW io.Writer) int {
	var o options
	fs := flag.NewFlagSet("ydl", flag.ContinueOnError)
	fs.SetOutput(errW)
	fs.IntVar(&o.Quality, "quality", 0, "cap video height in pixels")
	fs.BoolVar(&o.Audio, "audio", false, "download audio only")
	fs.BoolVar(&o.List, "list", false, "print the format table instead of downloading")
	fs.BoolVar(&o.List, "l", false, "shorthand for --list")
	fs.BoolVar(&o.Info, "info", false, "print metadata instead of downloading")
	fs.StringVar(&o.Format, "format", "", "download exactly this format id")
	fs.StringVar(&o.Out, "out", "", "output directory or file name")
	fs.IntVar(&o.Concurrent, "concurrent", 4, "segment download workers")
	fs.BoolVar(&o.Version, "version", false, "print version")
	fs.BoolVar(&o.Help, "help", false, "print help")
	fs.Usage = func() { fmt.Fprint(errW, usage) }
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if o.Version {
		fmt.Fprintln(outW, "ydl "+version)
		return 0
	}
	if o.Help {
		fmt.Fprint(outW, usage)
		return 0
	}
	if o.List && o.Info {
		fmt.Fprintln(errW, "ydl: --list and --info are mutually exclusive")
		return 2
	}
	o.URLs = fs.Args()
	if len(o.URLs) == 0 {
		fmt.Fprint(errW, usage)
		return 2
	}
	if o.Concurrent < 1 {
		fmt.Fprintln(errW, "ydl: --concurrent must be at least 1")
		return 2
	}

	registerExtractors(newClient())

	code := 0
	for _, rawURL := range o.URLs {
		if c := runURL(context.Background(), o, rawURL, outW, errW); c != 0 {
			code = c
			break
		}
	}
	return code
}

var sharedClient *http.Client

// newClient is shared by every engine. ProxyFromEnvironment is explicit:
// corporate networks and sandboxes route through proxies, and honoring
// http_proxy/https_proxy is table stakes for a downloader.
func newClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
		},
	}
}

// registerExtractors fills the registry once, in priority order. The
// shared client is injected so proxy settings reach every extractor and
// engine without globals scattered around.
func registerExtractors(client *http.Client) {
	if sharedClient != nil {
		return
	}
	sharedClient = client
	ye := youtube.New()
	ye.Client = client
	de := dailymotion.New()
	de.Client = client
	ge := generic.New()
	ge.Client = client
	extract.Register(ye)
	extract.Register(de)
	extract.Register(ge)
}

// runURL resolves one URL: metadata for --list/--info, files otherwise.
func runURL(ctx context.Context, o options, rawURL string, outW, errW io.Writer) int {
	v, err := extract.Extract(ctx, rawURL)
	if err != nil {
		fmt.Fprintf(errW, "ydl: %v\n", err)
		return 1
	}
	if o.Info {
		printInfo(outW, v)
		return 0
	}
	if o.List {
		printFormats(outW, v)
		return 0
	}

	picked, err := extract.Pick(v.Formats, extract.Request{
		QualityCap: o.Quality,
		AudioOnly:  o.Audio,
		FormatID:   o.Format,
	})
	if err != nil {
		fmt.Fprintf(errW, "ydl: %v\n", err)
		return 1
	}

	if len(picked) == 2 {
		return downloadPair(ctx, o, v, picked, errW)
	}

	dest := outputPath(o, v, picked[0], false, 0)
	if err := saveOne(ctx, o, picked[0], dest, errW); err != nil {
		fmt.Fprintf(errW, "ydl: %v\n", err)
		return 1
	}
	fmt.Fprintf(errW, "saved: %s\n", dest)
	return 0
}

// saveOne downloads a single format into dest: directory creation,
// progress line, one save. The pair path shares it.
func saveOne(ctx context.Context, o options, f extract.Format, dest string, errW io.Writer) error {
	// a --out directory that does not exist yet is a request, not
	// an error — create it rather than making the user mkdir first
	if dir := filepath.Dir(dest); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tr := newTracker(errW)
	err := saveFormat(ctx, o, f, dest, func(done, total int64) { tr.update(done, total) })
	tr.finish()
	return err
}

// downloadPair handles an adaptive video+audio selection. Both tracks
// land on disk first; if both turn out to be fragmented MP4 — the shape
// DASH representations almost always ship — the native remuxer merges
// them into one .mp4. Anything else (HLS MPEG-TS, WebM, progressive
// MP4) keeps the honest two-file output, because concatenating those
// produces broken files and two files beat a broken one.
func downloadPair(ctx context.Context, o options, v *extract.Video, picked []extract.Format, errW io.Writer) int {
	paths := make([]string, len(picked))
	for i, f := range picked {
		dest := outputPath(o, v, f, true, i)
		if err := saveOne(ctx, o, f, dest, errW); err != nil {
			fmt.Fprintf(errW, "ydl: %v\n", err)
			return 1
		}
		paths[i] = dest
	}

	if mp4.Muxable(paths[0]) && mp4.Muxable(paths[1]) {
		out := outputPath(o, v, picked[0], false, 0)
		out = strings.TrimSuffix(out, filepath.Ext(out)) + ".mp4"
		if err := mp4.Mux(paths[0], paths[1], out); err != nil {
			// the merge refused — the two track files are still good
			fmt.Fprintf(errW, "ydl: native remux failed (%v) — keeping both track files\n", err)
			reportSaved(paths, errW)
			return 0
		}
		for _, p := range paths {
			os.Remove(p)
		}
		fmt.Fprintf(errW, "saved: %s\n", out)
		fmt.Fprintln(errW, "remuxed: video and audio merged natively into one file — no external tools")
		return 0
	}

	reportSaved(paths, errW)
	fmt.Fprintln(errW, "note: video and audio arrive as separate files — native remux needs both tracks to be fragmented MP4; join them with ffmpeg if you need one file")
	return 0
}

func reportSaved(paths []string, errW io.Writer) {
	for _, p := range paths {
		fmt.Fprintf(errW, "saved: %s\n", p)
	}
}

// saveFormat dispatches on the protocol the format carries.
func saveFormat(ctx context.Context, o options, f extract.Format, dest string, progress download.Progress) error {
	switch f.Protocol {
	case extract.ProtocolHLS:
		d := &hls.Downloader{Client: sharedClient, Workers: o.Concurrent}
		return d.Download(ctx, f.URL, dest, o.Quality, progress)
	case extract.ProtocolDash:
		d := &dash.Downloader{Client: sharedClient, Workers: o.Concurrent}
		return d.Download(ctx, f.URL, f.FormatID, dest, progress)
	default:
		return download.Download(ctx, sharedClient, f.URL, dest, progress)
	}
}

// outputPath decides where a format lands. The default name is the
// sanitized title plus the format extension; --out overrides with a
// directory or a full file name. Adaptive pairs get .video/.audio
// suffixes because two files cannot share one name.
func outputPath(o options, v *extract.Video, f extract.Format, pair bool, part int) string {
	base := sanitizeTitle(v)
	var name string
	switch {
	case o.Out == "":
		name = base + "." + f.Ext
	case isDirectory(o.Out):
		name = filepath.Join(o.Out, base+"."+f.Ext)
	default:
		name = o.Out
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
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == ' ', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	s = strings.TrimSpace(b.String())
	if len(s) > 80 {
		s = s[:80]
	}
	if s == "" {
		s = "video"
	}
	return s
}
