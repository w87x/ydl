// Package main is the ydl command: flags only, no subcommands — every
// invocation is the same verb (fetch this URL) with different adverbs.
// The engine lives in the library package (github.com/w87x/ydl); this
// file is presentation, argument parsing and exit codes, nothing else.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/w87x/ydl"
)

const usage = `ydl — a native Go media downloader

usage:
  ydl [flags] URL [URL...]

flags:
  --quality N      cap video height in pixels (e.g. 720)
  --audio          download audio only
  --playlist       walk a playlist URL and process every entry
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
  ydl --playlist --list https://www.youtube.com/playlist?list=PL...
  ydl https://example.com/files/podcast.mp3
`

type options struct {
	Quality    int
	Audio      bool
	List       bool
	Info       bool
	Playlist   bool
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
	fs := flag.NewFlagSet("ydl", flag.ContinueOnError)
	fs.SetOutput(errW)
	var o options
	fs.IntVar(&o.Quality, "quality", 0, "cap video height in pixels")
	fs.BoolVar(&o.Audio, "audio", false, "download audio only")
	fs.BoolVar(&o.List, "list", false, "print the format table instead of downloading")
	fs.BoolVar(&o.List, "l", false, "shorthand for --list")
	fs.BoolVar(&o.Info, "info", false, "print metadata instead of downloading")
	fs.StringVar(&o.Format, "format", "", "download exactly this format id")
	fs.StringVar(&o.Out, "out", "", "output directory or file name")
	fs.BoolVar(&o.Playlist, "playlist", false, "walk a playlist URL and process every entry")
	fs.IntVar(&o.Concurrent, "concurrent", 4, "segment download workers")
	fs.BoolVar(&o.Version, "version", false, "print version")
	fs.BoolVar(&o.Help, "help", false, "print help")
	fs.Usage = func() { fmt.Fprint(errW, usage) }
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if o.Version {
		fmt.Fprintln(outW, "ydl "+ydl.Version)
		return 0
	}
	if o.Help {
		fmt.Fprint(errW, usage)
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

	code := 0
	for _, rawURL := range o.URLs {
		if c := runURL(context.Background(), o, rawURL, outW, errW); c != 0 {
			code = c
			break
		}
	}
	return code
}

// runURL resolves one URL: metadata for --list/--info, files otherwise.
// With --playlist the URL names a playlist, and every entry in it gets
// the same treatment in turn.
func runURL(ctx context.Context, o options, rawURL string, outW, errW io.Writer) int {
	if o.Playlist {
		return runPlaylistURL(ctx, o, rawURL, outW, errW)
	}
	return runVideo(ctx, o, rawURL, outW, errW)
}

// runPlaylistURL walks one playlist URL. Per-entry failures are not
// fatal: the point of a playlist run is to get through the list, so a
// dead entry is reported at the end and only a fully dead run — or a
// dead playlist itself — exits non-zero.
func runPlaylistURL(ctx context.Context, o options, rawURL string, outW, errW io.Writer) int {
	entries, err := ydl.Playlist(ctx, rawURL)
	if err != nil {
		fmt.Fprintf(errW, "ydl: %v\n", err)
		return 1
	}
	if o.List || o.Info {
		printPlaylist(outW, entries)
		return 0
	}

	var failed []ydl.PlaylistEntry
	for i, ent := range entries {
		fmt.Fprintf(errW, "[%d/%d] %s\n", i+1, len(entries), playlistLabel(ent))
		if ent.URL == "" {
			// an entry the extractor could not address cannot be
			// fetched; count it failed rather than guessing a URL
			fmt.Fprintf(errW, "ydl: entry %s has no URL\n", ent.ID)
			failed = append(failed, ent)
			continue
		}
		if runVideo(ctx, o, ent.URL, outW, errW) != 0 {
			failed = append(failed, ent)
		}
	}
	if len(failed) == len(entries) {
		fmt.Fprintf(errW, "ydl: every entry of the playlist failed (%d of %d)\n", len(failed), len(entries))
		return 1
	}
	if len(failed) > 0 {
		fmt.Fprintf(errW, "playlist finished: %d of %d entries failed:\n", len(failed), len(entries))
		for _, ent := range failed {
			fmt.Fprintf(errW, "  %s\n", playlistLabel(ent))
		}
	}
	return 0
}

func playlistLabel(ent ydl.PlaylistEntry) string {
	if ent.Title == "" {
		return ent.ID
	}
	return ent.Title + " (" + ent.ID + ")"
}

// runVideo fetches one URL end to end: metadata for --list/--info,
// files otherwise.
func runVideo(ctx context.Context, o options, rawURL string, outW, errW io.Writer) int {
	if o.Info || o.List {
		v, err := ydl.Probe(ctx, rawURL)
		if err != nil {
			fmt.Fprintf(errW, "ydl: %v\n", err)
			return 1
		}
		if o.Info {
			printInfo(outW, v)
		} else {
			printFormats(outW, v)
		}
		return 0
	}

	tr := newTracker(errW)
	res, err := ydl.Download(ctx, rawURL, ydl.Options{
		Quality:    o.Quality,
		AudioOnly:  o.Audio,
		FormatID:   o.Format,
		Out:        o.Out,
		Concurrent: o.Concurrent,
	}, func(done, total int64) { tr.update(done, total) })
	tr.finish()
	if err != nil {
		fmt.Fprintf(errW, "ydl: %v\n", err)
		return 1
	}
	for _, p := range res.Files {
		fmt.Fprintf(errW, "saved: %s\n", p)
	}
	if res.Remuxed {
		fmt.Fprintln(errW, "remuxed: video and audio merged natively into one file — no external tools")
	} else if len(res.Files) > 1 {
		fmt.Fprintln(errW, "note: video and audio arrive as separate files — native remux needs both tracks to be fragmented MP4; join them with ffmpeg if you need one file")
	}
	return 0
}
