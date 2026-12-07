// Package vimeo extracts stream URLs from the public player config
// endpoint. The endpoint answers JSON with a progressive list of direct
// MP4 renditions and, when the upload is newer than the progressive
// pipeline, an HLS master instead — the extractor offers whichever it
// finds, preferring direct files (one plain HTTP download, no remux).
package vimeo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/w87x/ydl/internal/download"
	"github.com/w87x/ydl/internal/extract"
	"github.com/w87x/ydl/internal/hls"
)

const (
	configBase = "https://player.vimeo.com/video/"
	userAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64)"
)

// apiConfig is the slice of the config answer the extractor reads.
type apiConfig struct {
	Video struct {
		Title    string `json:"title"`
		Duration int64  `json:"duration"` // seconds
		Owner    struct {
			Name string `json:"name"`
		} `json:"owner"`
	} `json:"video"`
	Request struct {
		Files struct {
			Progressive []struct {
				URL      string `json:"url"`
				Quality  string `json:"quality"` // "1080p" on modern uploads, "sd"/"hd" on old ones
				MimeType string `json:"mime_type"`
				Width    int    `json:"width"`
				Height   int    `json:"height"`
				FPS      int    `json:"fps"`
			} `json:"progressive"`
			HLS struct {
				DefaultCDN string `json:"default_cdn"`
				CDNs       map[string]struct {
					URL string `json:"url"`
				} `json:"cdns"`
			} `json:"hls"`
		} `json:"files"`
	} `json:"request"`
}

// Extractor implements extract.Extractor for Vimeo URLs.
type Extractor struct {
	Client *http.Client
}

// New returns a Vimeo extractor with default settings.
func New() *Extractor { return &Extractor{} }

// Suitable claims vimeo.com video pages and player embeds.
func (e *Extractor) Suitable(rawURL string) bool { return videoID(rawURL) != "" }

// videoID digs the numeric id out of the URL shapes Vimeo serves:
// vimeo.com/{id} pages and player.vimeo.com/video/{id} embeds. Channel
// and showcase paths are not claimed — v0.3 supports the plain page.
func videoID(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "vimeo.com" && host != "www.vimeo.com" && host != "player.vimeo.com" {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 && parts[0] == "video" {
		parts = parts[1:]
	}
	if len(parts) == 0 {
		return ""
	}
	id := parts[0]
	if len(id) < 6 || len(id) > 10 {
		return ""
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return id
}

// Extract calls the player config and maps its files onto formats.
func (e *Extractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	client := e.Client
	if client == nil {
		client = http.DefaultClient
	}
	id := videoID(rawURL)
	if id == "" {
		return nil, fmt.Errorf("could not find a video id in %s", rawURL)
	}
	page := "https://vimeo.com/" + id

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, configBase+id+"/config", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Referer", page)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vimeo config: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vimeo config: status %s for %s", resp.Status, id)
	}
	var ac apiConfig
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&ac); err != nil {
		return nil, fmt.Errorf("parsing vimeo config: %w", err)
	}
	if ac.Video.Title == "" && len(ac.Request.Files.Progressive) == 0 && ac.Request.Files.HLS.CDNs == nil {
		return nil, fmt.Errorf("vimeo video %s not found, private or removed", id)
	}

	v := &extract.Video{
		ID:          id,
		Title:       ac.Video.Title,
		Uploader:    ac.Video.Owner.Name,
		DurationSec: ac.Video.Duration,
		WebpageURL:  page,
	}

	// Progressive renditions are complete muxed MP4 files on a CDN: the
	// cheapest possible download, so they come first.
	for _, p := range ac.Request.Files.Progressive {
		if p.URL == "" {
			continue
		}
		height := p.Height
		if height == 0 {
			height = qualityHeight(p.Quality)
		}
		note := "MP4 " + p.Quality
		if height > 0 {
			note = fmt.Sprintf("MP4 %dp", height)
		}
		v.Formats = append(v.Formats, extract.Format{
			FormatID: fmt.Sprintf("mp4-%d", height),
			Ext:      "mp4",
			URL:      p.URL,
			Height:   height,
			FPS:      p.FPS,
			VCodec:   "video",
			ACodec:   "audio",
			Protocol: extract.ProtocolHTTP,
			Note:     note,
		})
	}

	// Newer uploads skip progressive files and serve an adaptive master
	// only; enumerate its renditions so the format table still shows
	// real heights. Same negotiation, different pipe.
	if hlsURL := ac.Request.Files.HLS.CDNs[ac.Request.Files.HLS.DefaultCDN].URL; hlsURL != "" {
		data, err := download.Fetch(ctx, client, hlsURL)
		if err != nil {
			return nil, fmt.Errorf("fetching the vimeo stream manifest: %w", err)
		}
		master, err := hls.ParseMaster(data)
		if err != nil {
			return nil, fmt.Errorf("parsing the vimeo stream manifest: %w", err)
		}
		// Vimeo writes variant URIs relative to the master — the site
		// player resolves them against it, and so must the extractor,
		// because a format URL that is not absolute cannot be fetched.
		base, _ := url.Parse(hlsURL)
		seen := map[int]bool{}
		for _, variant := range master.Variants {
			if seen[variant.Height] {
				continue
			}
			seen[variant.Height] = true
			uri := variant.URI
			if base != nil {
				if ref, err := base.Parse(uri); err == nil && ref.IsAbs() {
					uri = ref.String()
				}
			}
			v.Formats = append(v.Formats, extract.Format{
				FormatID: fmt.Sprintf("hls-%d", variant.Height),
				Ext:      "ts",
				URL:      uri,
				Height:   variant.Height,
				VCodec:   "video",
				ACodec:   "audio",
				Protocol: extract.ProtocolHLS,
				Note:     fmt.Sprintf("HLS %dx%d", variant.Width, variant.Height),
			})
		}
	}

	if len(v.Formats) == 0 {
		return nil, fmt.Errorf("vimeo video %s exposes no downloadable stream — it may be DRM-protected, live, or require purchase", id)
	}
	return v, nil
}

// qualityHeight digs a pixel height out of a quality label: "1080p" is
// 1080, "sd" and friends carry no number and stay 0 honestly.
func qualityHeight(q string) int {
	digits := ""
	for _, c := range q {
		if c >= '0' && c <= '9' {
			digits += string(c)
		}
	}
	if digits == "" {
		return 0
	}
	h, _ := strconv.Atoi(digits)
	return h
}
