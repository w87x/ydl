// Package rutube extracts stream manifests from the Rutube play API.
// The site serves an HTML shell and lets its player fetch everything
// from api/play/options with the page URL as Referer — that call answers
// metadata plus an HLS master manifest (video_balancer), which the
// native HLS engine downloads directly.
package rutube

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/w87x/ydl/internal/download"
	"github.com/w87x/ydl/internal/extract"
	"github.com/w87x/ydl/internal/hls"
)

const (
	apiBase = "https://rutube.ru/api/play/options/"
	// playerVersion is the player revision the API expects; the shape
	// was pinned by watching the site player make this exact call.
	playerVersion = "4.1.8"
	userAgent     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64)"
)

// apiOptions is the slice of the play-options answer the extractor
// reads. Everything else the API returns (ads, skin, stat endpoints)
// is left unparsed on purpose.
type apiOptions struct {
	// VideoID is the hex id the page URL carries; the plain "id" field
	// here is an internal numeric key with no URL meaning.
	VideoID      string `json:"video_id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	DurationMS   int64  `json:"duration"` // milliseconds, unlike most APIs
	ThumbnailURL string `json:"thumbnail_url"`
	Author       struct {
		Name string `json:"name"`
	} `json:"author"`
	VideoBalancer struct {
		M3U8 string `json:"m3u8"`
	} `json:"video_balancer"`
}

// Extractor implements extract.Extractor for Rutube URLs.
type Extractor struct {
	Client *http.Client
}

// New returns a Rutube extractor with default settings.
func New() *Extractor { return &Extractor{} }

// Suitable claims rutube.ru video pages.
func (e *Extractor) Suitable(rawURL string) bool { return videoID(rawURL) != "" }

// videoID digs the video id out of the canonical page shape. Rutube ids
// are 32 hex characters; embeds and private links carry the same id but
// a different path, and v0.3 supports the public page only.
func videoID(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "rutube.ru" && host != "www.rutube.ru" {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "video" {
		return ""
	}
	id := strings.ToLower(parts[1])
	if len(id) != 32 {
		return ""
	}
	for _, c := range id {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return ""
		}
	}
	return id
}

// Extract calls the play API and maps its master manifest onto formats,
// one per rendition height.
func (e *Extractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	client := e.Client
	if client == nil {
		client = http.DefaultClient
	}
	id := videoID(rawURL)
	if id == "" {
		return nil, fmt.Errorf("could not find a video id in %s", rawURL)
	}
	page := "https://rutube.ru/video/" + id + "/"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+id+"/?p_version="+playerVersion, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	// Referer is load-bearing: the play API refuses calls that do not
	// name the page the player would sit on.
	req.Header.Set("Referer", page)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("rutube api: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rutube api: status %s for %s", resp.Status, id)
	}
	var ao apiOptions
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&ao); err != nil {
		return nil, fmt.Errorf("parsing rutube api response: %w", err)
	}
	if ao.VideoID == "" {
		return nil, fmt.Errorf("rutube video %s not found", id)
	}
	if ao.VideoBalancer.M3U8 == "" {
		return nil, fmt.Errorf("rutube video %s exposes no stream — it may be DRM-protected, region-locked or removed", id)
	}

	// The balancer URL is a master playlist; one format per rendition
	// gives the format table real heights to pick from.
	data, err := download.Fetch(ctx, client, ao.VideoBalancer.M3U8)
	if err != nil {
		return nil, fmt.Errorf("fetching the rutube stream manifest: %w", err)
	}
	master, err := hls.ParseMaster(data)
	if err != nil {
		return nil, fmt.Errorf("parsing the rutube stream manifest: %w", err)
	}

	v := &extract.Video{
		ID:          id,
		Title:       ao.Title,
		Description: ao.Description,
		Uploader:    ao.Author.Name,
		DurationSec: ao.DurationMS / 1000,
		WebpageURL:  page,
	}
	// Subtitles stay empty for now: the API carries a captions list but
	// the shape has not been observed on a captioned video, and guessing
	// at it would produce broken subtitle downloads. Silence beats junk.
	seen := map[int]bool{}
	for _, variant := range master.Variants {
		if seen[variant.Height] {
			continue // rutube lists each rendition twice, one CDN each; the first answers
		}
		seen[variant.Height] = true
		v.Formats = append(v.Formats, extract.Format{
			FormatID: fmt.Sprintf("hls-%d", variant.Height),
			Ext:      "ts",
			URL:      variant.URI,
			Height:   variant.Height,
			VCodec:   "video",
			ACodec:   "audio",
			Protocol: extract.ProtocolHLS,
			Note:     fmt.Sprintf("HLS %dx%d", variant.Width, variant.Height),
		})
	}
	if len(v.Formats) == 0 {
		return nil, fmt.Errorf("rutube stream manifest for %s has no variants", id)
	}
	return v, nil
}
