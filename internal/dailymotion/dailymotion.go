// Package dailymotion extracts video metadata and stream manifests from
// the official Dailymotion Graph API. The API is public and needs no key;
// it answers JSON, and the qualities map carries one HLS manifest per
// resolution, which the native HLS engine downloads directly.
package dailymotion

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/w87x/ydl/internal/extract"
)

// apiBase is the public Graph API endpoint.
const apiBase = "https://api.dailymotion.com/video/"

// apiFields asks for exactly what the model needs — requesting the whole
// object would pull formats ydl cannot use.
const apiFields = "id,title,duration,owner.screenname,qualities"

type apiVideo struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Duration int64  `json:"duration"`
	Owner    struct {
		Screenname string `json:"screenname"`
	} `json:"owner"`
	Qualities map[string][]apiStream `json:"qualities"`
}

type apiStream struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// Extractor implements extract.Extractor for Dailymotion URLs.
type Extractor struct {
	Client *http.Client
}

// New returns a Dailymotion extractor with default settings.
func New() *Extractor { return &Extractor{} }

// Suitable claims dailymotion.com video pages and dai.ly short links.
func (e *Extractor) Suitable(rawURL string) bool {
	return videoID(rawURL) != ""
}

// videoID digs the video id out of the URL shapes Dailymotion serves.
// IDs are alphanumeric; the _slug suffix on canonical URLs is dropped.
func videoID(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "dailymotion.com" && host != "www.dailymotion.com" && host != "dai.ly" {
		return ""
	}
	if host == "dai.ly" {
		return firstSegment(u.Path)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "video" {
		return ""
	}
	id := parts[1]
	if idx := strings.IndexByte(id, '_'); idx > 0 {
		id = id[:idx]
	}
	return id
}

func firstSegment(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

// Extract calls the Graph API and maps the qualities map onto HLS formats.
func (e *Extractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	client := e.Client
	if client == nil {
		client = http.DefaultClient
	}
	id := videoID(rawURL)
	if id == "" {
		return nil, fmt.Errorf("could not find a video id in %s", rawURL)
	}

	apiURL := apiBase + id + "?fields=" + apiFields
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dailymotion api: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dailymotion api: status %s for %s", resp.Status, id)
	}
	var av apiVideo
	if err := json.NewDecoder(resp.Body).Decode(&av); err != nil {
		return nil, fmt.Errorf("parsing dailymotion api response: %w", err)
	}
	if av.ID == "" {
		return nil, fmt.Errorf("dailymotion video %s not found", id)
	}

	v := &extract.Video{
		ID:          av.ID,
		Title:       av.Title,
		Uploader:    av.Owner.Screenname,
		DurationSec: av.Duration,
		WebpageURL:  rawURL,
	}

	// qualities maps a label (auto, 144, ..., 1080) to a list of streams;
	// the list holds one HLS manifest and possibly other types. Heights
	// come from the label; auto means unknown, which stays 0 honestly.
	for quality, streams := range av.Qualities {
		height, _ := strconv.Atoi(quality)
		for _, s := range streams {
			if s.Type != "application/x-mpegURL" || s.URL == "" {
				continue
			}
			note := "HLS " + quality
			if quality == "auto" {
				note = "HLS adaptive"
			}
			v.Formats = append(v.Formats, extract.Format{
				FormatID: "hls-" + quality,
				Ext:      "ts",
				URL:      s.URL,
				Height:   height,
				VCodec:   "video",
				ACodec:   "audio",
				Protocol: extract.ProtocolHLS,
				Note:     note,
			})
			break
		}
	}
	if len(v.Formats) == 0 {
		return nil, fmt.Errorf("dailymotion video %s exposes no HLS streams", id)
	}
	return v, nil
}
