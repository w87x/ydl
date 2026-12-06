// Package generic is the extractor of last resort: direct media files,
// HLS manifests and DASH manifests. It registers after every site
// extractor, because Suitable answers yes for anything ending in a
// known media extension.
package generic

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/w87x/ydl/internal/dash"
	"github.com/w87x/ydl/internal/download"
	"github.com/w87x/ydl/internal/extract"
	"github.com/w87x/ydl/internal/hls"
)

// directExts are the extensions treated as one downloadable media file.
// Video containers count as muxed (both codecs non-empty) because a file
// with a picture in it carries its own sound; audio extensions are
// audio-only. The codec strings are honestly unknown — what matters to
// selection is whether a rendition has picture, sound or both.
var directExts = map[string]bool{
	"mp4": true, "m4v": true, "webm": true, "mkv": true, "mov": true,
	"mp3": true, "m4a": true, "ogg": true, "opus": true, "wav": true, "flac": true,
}

var audioExts = map[string]bool{
	"mp3": true, "m4a": true, "ogg": true, "opus": true, "wav": true, "flac": true,
}

// Extractor handles direct URLs.
type Extractor struct {
	Client *http.Client
}

// New returns the generic extractor with default settings.
func New() *Extractor { return &Extractor{} }

func extOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(path.Ext(u.Path), "."))
}

// Suitable claims direct media files, m3u8 playlists and MPD manifests.
func (e *Extractor) Suitable(rawURL string) bool {
	ext := extOf(rawURL)
	return directExts[ext] || ext == "m3u8" || ext == "mpd"
}

// Extract probes the URL and builds the format catalog: one format for a
// direct file, one per HLS variant or DASH representation.
func (e *Extractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	client := e.Client
	if client == nil {
		client = http.DefaultClient
	}

	switch ext := extOf(rawURL); ext {
	case "m3u8":
		return e.extractHLS(ctx, client, rawURL)
	case "mpd":
		return e.extractDASH(ctx, client, rawURL)
	default:
		return e.extractDirect(ctx, client, rawURL, ext)
	}
}

// extractDirect runs a HEAD for size and content type. Some servers
// reject HEAD outright, so the fallback is a one-byte Range GET, which
// every sane server answers.
func (e *Extractor) extractDirect(ctx context.Context, client *http.Client, rawURL, ext string) (*extract.Video, error) {
	size, err := probeSize(ctx, client, rawURL)
	if err != nil {
		return nil, err
	}

	f := extract.Format{
		FormatID: "direct",
		Ext:      ext,
		URL:      rawURL,
		Filesize: size,
		Protocol: extract.ProtocolHTTP,
		Note:     "direct download",
	}
	if audioExts[ext] {
		f.ACodec = "audio"
	} else {
		f.VCodec = "video"
		f.ACodec = "audio"
	}

	u, _ := url.Parse(rawURL)
	name := path.Base(u.Path)
	// the title drops the extension; the format Ext carries it, and
	// stacking both would name files video.mp4.mp4
	title := strings.TrimSuffix(name, path.Ext(name))
	return &extract.Video{
		ID:         name,
		Title:      title,
		WebpageURL: rawURL,
		Formats:    []extract.Format{f},
	}, nil
}

func probeSize(ctx context.Context, client *http.Client, rawURL string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.ContentLength, nil
		}
	}

	// HEAD refused — ask for one byte instead; Content-Range carries the
	// total even when Content-Length is just the slice
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err = client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("probing %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			var total int64
			if _, err := fmt.Sscanf(cr, "bytes %d-%d/%d", new(int64), new(int64), &total); err == nil {
				return total, nil
			}
		}
		return resp.ContentLength, nil
	}
	return 0, fmt.Errorf("probing %s: status %s", rawURL, resp.Status)
}

// extractHLS reads the playlist. A master playlist becomes one format per
// variant with real heights; a plain media playlist becomes a single
// format. The engine re-resolves masters, so variant URLs stay as found.
func (e *Extractor) extractHLS(ctx context.Context, client *http.Client, rawURL string) (*extract.Video, error) {
	data, err := download.Fetch(ctx, client, rawURL)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(rawURL)
	name := path.Base(u.Path)

	v := &extract.Video{
		ID:         name,
		Title:      strings.TrimSuffix(name, path.Ext(name)),
		WebpageURL: rawURL,
	}

	mk := func(uri string, height int, note string) extract.Format {
		return extract.Format{
			FormatID: fmt.Sprintf("hls-%d", height),
			Ext:      "ts",
			URL:      uri,
			Height:   height,
			VCodec:   "video",
			ACodec:   "audio",
			Protocol: extract.ProtocolHLS,
			Note:     note,
		}
	}

	if hls.IsMaster(data) {
		master, err := hls.ParseMaster(data)
		if err != nil {
			return nil, err
		}
		for _, variant := range master.Variants {
			v.Formats = append(v.Formats, mk(variant.URI, variant.Height, fmt.Sprintf("HLS %dx%d", variant.Width, variant.Height)))
		}
		if len(v.Formats) == 0 {
			return nil, fmt.Errorf("master playlist %s has no variants", rawURL)
		}
		return v, nil
	}

	media, err := hls.ParseMedia(data)
	if err != nil {
		return nil, err
	}
	if media.Live {
		return nil, fmt.Errorf("%s is a live stream — live capture is not supported yet", rawURL)
	}
	v.Formats = append(v.Formats, mk(rawURL, 0, "HLS"))
	return v, nil
}

// extractDASH reads the MPD and lists one format per representation of
// the first period, so quality selection works before anything is
// downloaded.
func (e *Extractor) extractDASH(ctx context.Context, client *http.Client, rawURL string) (*extract.Video, error) {
	data, err := download.Fetch(ctx, client, rawURL)
	if err != nil {
		return nil, err
	}
	mpd, err := dash.ParseMPD(data)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(mpd.Type, "dynamic") {
		return nil, fmt.Errorf("%s is a dynamic (live) MPD — live capture is not supported yet", rawURL)
	}
	presentationSec, _ := mpd.DurationSeconds()

	u, _ := url.Parse(rawURL)
	v := &extract.Video{
		ID:         path.Base(u.Path),
		Title:      "DASH stream",
		WebpageURL: rawURL,
	}
	// the mime type lives on the AdaptationSet and is inherited by each
	// representation, so the walk keeps the set in hand
	for pi := range mpd.Periods {
		for ai := range mpd.Periods[pi].AdaptationSets {
			set := &mpd.Periods[pi].AdaptationSets[ai]
			for ri := range set.Representations {
				rep := &set.Representations[ri]
				f := extract.Format{
					FormatID: rep.ID,
					URL:      rawURL,
					Height:   rep.Height,
					Protocol: extract.ProtocolDash,
					Note:     strings.TrimSpace(set.MimeType + " " + rep.Codecs),
				}
				if strings.HasPrefix(set.MimeType, "audio/") || set.ContentType == "audio" {
					f.Ext = "m4a"
					f.ACodec = rep.Codecs
				} else {
					f.Ext = "mp4"
					f.VCodec = rep.Codecs
				}
				if presentationSec > 0 && rep.Bandwidth > 0 {
					f.Filesize = int64(float64(rep.Bandwidth) * presentationSec / 8)
				}
				v.Formats = append(v.Formats, f)
			}
		}
	}
	if len(v.Formats) == 0 {
		return nil, fmt.Errorf("MPD %s exposes no representations", rawURL)
	}
	return v, nil
}
