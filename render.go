package main

// render.go: everything the user reads. The progress line rewrites
// itself with carriage returns — one download occupies one line of the
// terminal, not a scrolling wall of percentages. Writing goes to an
// io.Writer so tests see exactly what a terminal would.

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/w87x/ydl/internal/extract"
)

// tracker renders a single progress line from (done, total) callbacks.
// A total of 0 means unknown and the line switches to bytes-only — the
// honest mode for HLS, where segment sizes are discovered as they land.
type tracker struct {
	w       io.Writer
	start   time.Time
	painted bool
	lastLen int
}

func newTracker(w io.Writer) *tracker {
	return &tracker{w: w, start: time.Now()}
}

func (t *tracker) update(done, total int64) {
	speed := float64(done) / time.Since(t.start).Seconds()
	var line string
	switch {
	case total > 0 && speed > 0:
		eta := float64(total-done) / speed
		line = fmt.Sprintf("%.1f%%  %s/s  ETA %s",
			float64(done)/float64(total)*100, humanBytes(int64(speed)), humanClock(eta))
	case total > 0:
		line = fmt.Sprintf("%.1f%%", float64(done)/float64(total)*100)
	default:
		line = fmt.Sprintf("%s  %s/s", humanBytes(done), humanBytes(int64(speed)))
	}
	// pad over the previous line so a shorter repaint erases its tail
	if t.lastLen > len(line) {
		line += strings.Repeat(" ", t.lastLen-len(line))
	}
	t.lastLen = len(line)
	fmt.Fprint(t.w, "\r"+line)
	t.painted = true
}

// finish ends the progress line so the next output starts on a fresh row.
func (t *tracker) finish() {
	if t.painted {
		fmt.Fprintln(t.w)
	}
}

// printFormats writes the condensed catalog, one line per format. The
// point is answerability: which rendition, how big, what it contains.
func printFormats(w io.Writer, v *extract.Video) {
	for _, f := range v.Formats {
		res := "?"
		switch {
		case f.AudioOnly():
			res = "audio"
		case f.Height > 0:
			res = fmt.Sprintf("%dp", f.Height)
		}
		fps := ""
		if f.FPS > 0 {
			fps = fmt.Sprintf("%dfps", f.FPS)
		}
		fmt.Fprintf(w, "%-10s %-5s %-7s %-6s %10s  %s\n",
			f.FormatID, f.Ext, res, fps, humanBytes(f.Filesize), f.Note)
	}
	if v.IsLive {
		fmt.Fprintln(w, "note: this item reports as live content")
	}
}

// printPlaylist writes the entry list: index, id, title. Fifty lines
// is plenty to read in a terminal; longer lists get a count instead of
// a wall.
func printPlaylist(w io.Writer, entries []extract.PlaylistEntry) {
	const cap = 50
	for i, e := range entries {
		if i == cap {
			fmt.Fprintf(w, "... +%d more\n", len(entries)-cap)
			return
		}
		title := e.Title
		if title == "" {
			title = "(no title)"
		}
		fmt.Fprintf(w, "%4d  %-15s %s\n", i+1, e.ID, title)
	}
}

// printInfo writes the metadata block. Only fields that exist are shown
// — blank lines for missing data are noise, not information.
func printInfo(w io.Writer, v *extract.Video) {
	rows := []struct {
		key string
		val string
	}{
		{"title", v.Title},
		{"uploader", v.Uploader},
		{"duration", humanDuration(v.DurationSec)},
		{"id", v.ID},
		{"url", v.WebpageURL},
	}
	if v.IsLive {
		rows = append(rows, struct{ key, val string }{"live", "yes"})
	}
	for _, r := range rows {
		if r.val != "" {
			fmt.Fprintf(w, "%-10s %s\n", r.key+":", r.val)
		}
	}
	if v.Description != "" {
		desc := strings.SplitN(v.Description, "\n", 2)[0]
		if len(desc) > 100 {
			desc = desc[:100] + "..."
		}
		fmt.Fprintf(w, "%-10s %s\n", "about:", desc)
	}
	fmt.Fprintf(w, "%-10s %d\n", "formats:", len(v.Formats))
	// caption languages, condensed: a dozen codes with a +N note —
	// the question --info answers is what exists, not a wall of codes
	if len(v.Subtitles) > 0 {
		const cap = 12
		shown := v.Subtitles
		note := ""
		if len(shown) > cap {
			shown = shown[:cap]
			note = fmt.Sprintf(" +%d more", len(v.Subtitles)-cap)
		}
		fmt.Fprintf(w, "%-10s %s%s\n", "subtitles:", strings.Join(shown, ", "), note)
	}
}
