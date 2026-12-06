// Package extract defines the model every extractor fills in and the
// registry that routes a URL to the extractor that understands it.
//
// The shape is deliberately small. An extractor that cannot determine a
// field leaves it zero and the UI hides it, rather than inventing a value.
// Dishonest metadata is worse than missing metadata.
package extract

import (
	"context"
	"fmt"
)

// Protocol names the download engine a Format needs. The engines live in
// their own packages; this string is the dispatch key between them.
const (
	ProtocolHTTP = "http"
	ProtocolHLS  = "hls"
	ProtocolDash = "dash"
)

// Format is one downloadable rendition of a video.
type Format struct {
	FormatID string
	Ext      string
	URL      string
	Height   int
	FPS      int
	Filesize int64
	VCodec   string
	ACodec   string
	Protocol string
	Note     string
}

// Muxed reports whether the format carries both picture and sound in one
// file. Direct downloads and HLS variants are muxed by construction.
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
	DurationSec int64
	UploadDate  string
	WebpageURL  string
	Description string
	Formats     []Format
	IsLive      bool
	// Subtitles lists the language codes of the available caption
	// tracks, in catalog order. Empty means the extractor found none —
	// which is different from a site with no captions support, and the
	// UI stays quiet either way.
	Subtitles []string
}

// Extractor pulls metadata and stream URLs for the URLs one site serves.
type Extractor interface {
	// Suitable reports whether this extractor understands the URL.
	Suitable(url string) bool
	// Extract fetches metadata and format URLs for the URL.
	Extract(ctx context.Context, url string) (*Video, error)
}

// PlaylistEntry is one item of a site playlist: enough to list it and
// to fetch it, nothing more. Titles can be empty — private or deleted
// videos still have ids. URL is the canonical single-item URL the
// extractor fills in, so the CLI never has to guess how a site
// addresses its entries.
type PlaylistEntry struct {
	ID    string
	Title string
	URL   string
}

// PlaylistExtractor is the optional second half of an extractor:
// walking a playlist URL into its entries. Extractors that cannot
// walk playlists simply do not implement it, and the CLI says so
// instead of guessing.
type PlaylistExtractor interface {
	Extractor
	// Playlist resolves the entries of a playlist URL, in playlist
	// order, following continuation pages to the end.
	Playlist(ctx context.Context, url string) ([]PlaylistEntry, error)
}

// extractors holds the registry, most-specific first. youtube and
// dailymotion must register before generic, because generic claims any
// URL ending in a media extension. main.go registers in that order
// explicitly instead of relying on package init order.
var extractors []Extractor

// Register appends an extractor to the registry.
func Register(e Extractor) { extractors = append(extractors, e) }

// Find returns the first extractor that claims the URL, or nil.
func Find(url string) Extractor {
	for _, e := range extractors {
		if e.Suitable(url) {
			return e
		}
	}
	return nil
}

// Extract routes the URL through the registry and runs the first match.
func Extract(ctx context.Context, url string) (*Video, error) {
	e := Find(url)
	if e == nil {
		return nil, fmt.Errorf("no extractor for %s — v0.1 supports youtube, dailymotion and direct media or manifest URLs", url)
	}
	return e.Extract(ctx, url)
}
