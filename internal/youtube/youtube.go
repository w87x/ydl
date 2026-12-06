// Package youtube extracts video metadata and direct stream URLs from
// YouTube through InnerTube — the JSON API the official players themselves
// use. There is no scraping and, for now, no signature deciphering: when a
// client returns ciphered URLs, ydl moves on to the next client, and when
// every client ciphers, ydl fails with an honest error instead of
// pretending it can play that game.
package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/w87x/ydl/internal/extract"
)

const (
	// The InnerTube API key and the client versions below are public
	// constants compiled into every YouTube client build; yt-dlp documents
	// them in yt_dlp/extractor/youtube/_base.py. They are not secrets —
	// they identify a client, they do not authenticate anyone.
	apiKey = "AIzaSyA8eiZmM1FaDVjRy-df2KTyQ_vz_yYM39w"

	playerEndpoint = "https://www.youtube.com/youtubei/v1/player?key=" + apiKey
)

// clientSpec describes one InnerTube client persona. The order of the
// clients slice is the fallback order, and it matters: ANDROID and IOS
// historically serve un-ciphered URLs for most videos, while WEB needs
// more of the player environment to cooperate.
type clientSpec struct {
	Name    string
	Version string
	Context map[string]any
}

var clients = []clientSpec{
	{
		Name:    "ANDROID",
		Version: "19.09.37",
		Context: map[string]any{
			"androidSdkVersion": 30,
			"userAgent":         "com.google.android.youtube/19.09.37 (Linux; U; Android 11) gzip",
		},
	},
	{
		Name:    "IOS",
		Version: "19.09.3",
		Context: map[string]any{
			"deviceMake":  "Apple",
			"deviceModel": "iPhone14,3",
			"osName":      "iPhone",
			"osVersion":   "17.2.1.21C66",
			"userAgent":   "com.google.ios.youtube/19.09.3 (iPhone14,3; U; CPU iOS 15_6 like Mac OS X)",
		},
	},
	{
		Name:    "WEB",
		Version: "2.20240401.00.00",
		Context: map[string]any{
			"userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64)",
		},
	},
}

// Extractor implements extract.Extractor for YouTube URLs.
type Extractor struct {
	// Client is the HTTP client used for InnerTube. nil means default.
	Client *http.Client
	// Endpoint overrides the InnerTube URL; tests point it at a stub.
	Endpoint string
}

// New returns a YouTube extractor with default settings.
func New() *Extractor { return &Extractor{} }

// Suitable reports whether the URL points at YouTube. Playlist URLs are
// claimed too, so Extract can deliver the polite not-supported-yet error
// instead of the registry shrugging.
func (e *Extractor) Suitable(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com", "youtube-nocookie.com", "youtu.be":
		return true
	}
	return false
}

// Extract resolves one video through the InnerTube clients in order.
func (e *Extractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("bad URL %s: %w", rawURL, err)
	}

	id := videoID(u)
	if id == "" {
		// a bare list= URL is a playlist; without --playlist the user
		// asked for one video, so say how to get either outcome
		if u.Query().Get("list") != "" {
			return nil, fmt.Errorf("playlists are not downloaded by default — point ydl at a single video (watch?v=... or a youtu.be link), or pass --playlist to walk the list")
		}
		return nil, fmt.Errorf("could not find a video id in %s", rawURL)
	}
	// a URL carrying both list= and v= points at a video inside a
	// playlist; the video is what was asked for, so the list is ignored

	client := e.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	endpoint := e.Endpoint
	if endpoint == "" {
		endpoint = playerEndpoint
	}

	var attempts []string
	for _, c := range clients {
		video, err := e.tryClient(ctx, client, endpoint, c, id, rawURL)
		if err != nil {
			attempts = append(attempts, fmt.Sprintf("%s: %v", c.Name, err))
			continue
		}
		return video, nil
	}
	return nil, fmt.Errorf("could not extract %s — signature deciphering is on the roadmap and every InnerTube client failed (%s)", rawURL, strings.Join(attempts, "; "))
}

// tryClient runs one InnerTube player call and maps it onto the model.
func (e *Extractor) tryClient(ctx context.Context, client *http.Client, endpoint string, c clientSpec, id, rawURL string) (*extract.Video, error) {
	body, err := json.Marshal(playerRequest{
		Context: innertubeContext{
			Client: innertubeClient{
				ClientName:    c.Name,
				ClientVersion: c.Version,
				Hl:            "en",
				Gl:            "US",
				Extra:         c.Context,
			},
		},
		VideoID:        id,
		ContentCheckOk: true,
		RacyCheckOk:    true,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	return parsePlayerResponse(data, id, rawURL)
}

// playerRequest is the InnerTube POST body. The extra per-client fields
// ride along in Extra so the struct stays readable.
type playerRequest struct {
	Context        innertubeContext `json:"context"`
	VideoID        string           `json:"videoId"`
	ContentCheckOk bool             `json:"contentCheckOk"`
	RacyCheckOk    bool             `json:"racyCheckOk"`
}

type innertubeContext struct {
	Client innertubeClient `json:"client"`
}

type innertubeClient struct {
	ClientName    string         `json:"clientName"`
	ClientVersion string         `json:"clientVersion"`
	Hl            string         `json:"hl"`
	Gl            string         `json:"gl"`
	Extra         map[string]any `json:"-"`
}

// MarshalJSON folds the per-client extras into the client object; InnerTube
// expects a flat shape and encoding/json cannot flatten an embedded map.
func (c innertubeClient) MarshalJSON() ([]byte, error) {
	flat := make(map[string]any, len(c.Extra)+4)
	for k, v := range c.Extra {
		flat[k] = v
	}
	flat["clientName"] = c.ClientName
	flat["clientVersion"] = c.ClientVersion
	flat["hl"] = c.Hl
	flat["gl"] = c.Gl
	return json.Marshal(flat)
}

// playerResponse carries only the fields ydl reads. Anything unexpected in
// the real payload is ignored rather than rejected.
type playerResponse struct {
	PlayabilityStatus struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"playabilityStatus"`
	VideoDetails struct {
		VideoID          string `json:"videoId"`
		Title            string `json:"title"`
		Author           string `json:"author"`
		LengthSeconds    string `json:"lengthSeconds"`
		ShortDescription string `json:"shortDescription"`
		ViewCount        string `json:"viewCount"`
		IsLiveContent    bool   `json:"isLiveContent"`
	} `json:"videoDetails"`
	StreamingData struct {
		Formats         []streamFormat `json:"formats"`
		AdaptiveFormats []streamFormat `json:"adaptiveFormats"`
	} `json:"streamingData"`
	// captions carries the player caption catalog: one track per
	// language, each with a timedtext URL ydl does not download yet —
	// --info lists the languages so the user knows they exist
	Captions captionsResponse `json:"captions"`
}

// captionsResponse is the documented caption tracklist shape.
type captionsResponse struct {
	PlayerCaptionsTracklistRenderer struct {
		CaptionTracks []captionTrack `json:"captionTracks"`
	} `json:"playerCaptionsTracklistRenderer"`
}

type captionTrack struct {
	BaseURL      string `json:"baseUrl"`
	LanguageCode string `json:"languageCode"`
}

// streamFormat is one rendition. contentLength arrives as a JSON string
// even though it is a number, so it is parsed by hand below.
type streamFormat struct {
	Itag            int    `json:"itag"`
	URL             string `json:"url"`
	MimeType        string `json:"mimeType"`
	ContentLength   string `json:"contentLength"`
	QualityLabel    string `json:"qualityLabel"`
	SignatureCipher string `json:"signatureCipher"`
	Cipher          string `json:"cipher"`
}

// parsePlayerResponse turns raw InnerTube JSON into the model, filtering
// ciphered renditions. Exported fields on the Video are filled from
// videoDetails; the formats come from formats plus adaptiveFormats.
func parsePlayerResponse(data []byte, id, rawURL string) (*extract.Video, error) {
	var pr playerResponse
	if err := json.Unmarshal(data, &pr); err != nil {
		return nil, fmt.Errorf("parsing player response: %w", err)
	}
	if pr.PlayabilityStatus.Status != "" && pr.PlayabilityStatus.Status != "OK" {
		return nil, fmt.Errorf("playability %s: %s", pr.PlayabilityStatus.Status, pr.PlayabilityStatus.Reason)
	}

	v := &extract.Video{
		ID:          pr.VideoDetails.VideoID,
		Title:       pr.VideoDetails.Title,
		Uploader:    pr.VideoDetails.Author,
		WebpageURL:  rawURL,
		Description: pr.VideoDetails.ShortDescription,
		IsLive:      pr.VideoDetails.IsLiveContent,
	}
	if v.ID == "" {
		v.ID = id
	}
	if n, err := strconv.ParseInt(pr.VideoDetails.LengthSeconds, 10, 64); err == nil {
		v.DurationSec = n
	}
	// caption languages, deduplicated in catalog order — the same
	// language can appear twice (auto-generated plus human track)
	seenLang := map[string]bool{}
	for _, track := range pr.Captions.PlayerCaptionsTracklistRenderer.CaptionTracks {
		if track.LanguageCode == "" || seenLang[track.LanguageCode] {
			continue
		}
		seenLang[track.LanguageCode] = true
		v.Subtitles = append(v.Subtitles, track.LanguageCode)
	}

	// ciphered renditions are skipped one by one; the count decides
	// whether this client was useful at all
	skipped := 0
	add := func(sfs []streamFormat) {
		for _, sf := range sfs {
			if ciphered(sf) {
				skipped++
				continue
			}
			if f, ok := toFormat(sf); ok {
				v.Formats = append(v.Formats, f)
			}
		}
	}
	add(pr.StreamingData.Formats)
	add(pr.StreamingData.AdaptiveFormats)

	if len(v.Formats) == 0 {
		if skipped > 0 {
			return nil, fmt.Errorf("all %d renditions are ciphered", skipped)
		}
		return nil, fmt.Errorf("no stream data in the player response")
	}
	return v, nil
}

// ciphered reports whether a rendition needs the signature dance: either
// the URL is missing entirely (the signatureCipher field carries it in
// scrambled pieces) or it carries an s= parameter that must be transformed.
func ciphered(sf streamFormat) bool {
	if sf.URL == "" || sf.SignatureCipher != "" || sf.Cipher != "" {
		return true
	}
	if u, err := url.Parse(sf.URL); err == nil {
		if u.Query().Has("s") {
			return true
		}
	}
	return false
}

// toFormat maps a stream rendition onto the model using the itag table
// for container, height and fps — the server sends the itag plus a
// mimeType, and the meaning of the number lives in the table.
func toFormat(sf streamFormat) (extract.Format, bool) {
	info, known := itagTable[sf.Itag]
	f := extract.Format{
		FormatID: strconv.Itoa(sf.Itag),
		URL:      sf.URL,
		Protocol: extract.ProtocolHTTP,
		Note:     sf.QualityLabel,
	}
	if known {
		f.Ext = info.Ext
		f.Height = info.Height
		f.FPS = info.FPS
	} else {
		// unknown itag: still honest, just sparser
		f.Ext = "bin"
		f.Note = strings.TrimSpace(sf.QualityLabel + " unknown itag")
	}
	parseMime(sf.MimeType, &f)
	if n, err := strconv.ParseInt(sf.ContentLength, 10, 64); err == nil {
		f.Filesize = n
	}
	return f, true
}

// parseMime splits a YouTube mimeType like
// video/mp4; codecs="avc1.640028, mp4a.40.2" into codec slots. An audio
// type leaves the video slot empty, which is exactly what selection needs.
func parseMime(mt string, f *extract.Format) {
	mt = strings.TrimSpace(mt)
	if mt == "" {
		return
	}
	mediaType, params, _ := strings.Cut(mt, ";")
	subtype := mediaType
	if _, s, ok := strings.Cut(mediaType, "/"); ok {
		subtype = s
	}
	var codecs []string
	if idx := strings.Index(params, "codecs="); idx >= 0 {
		rest := params[idx+len("codecs="):]
		rest = strings.Trim(rest, `"`)
		for _, c := range strings.Split(rest, ",") {
			c = strings.TrimSpace(c)
			if c != "" {
				codecs = append(codecs, c)
			}
		}
	}
	for _, c := range codecs {
		if isAudioCodec(c) {
			f.ACodec = c
		} else {
			f.VCodec = c
		}
	}
	// the itag table knows the real container; subtype is only a fallback
	// for unknown itags
	if f.Ext == "" || f.Ext == "bin" {
		f.Ext = subtype
	}
	if strings.HasPrefix(mediaType, "audio/") {
		f.VCodec = ""
	}
}

func isAudioCodec(c string) bool {
	switch {
	case strings.HasPrefix(c, "mp4a"),
		strings.HasPrefix(c, "opus"),
		strings.HasPrefix(c, "vorbis"),
		strings.HasPrefix(c, "ac-3"),
		strings.HasPrefix(c, "ec-3"),
		strings.HasPrefix(c, "mp3"):
		return true
	}
	return false
}

// videoID digs the eleven-character video id out of the URL shapes
// YouTube has accumulated: watch?v=, youtu.be/, shorts/, embed/, live/, v/.
// Non-YouTube hosts never yield an id, even with a familiar path.
func videoID(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "youtu.be":
		return firstPathSegment(u.Path)
	case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com", "youtube-nocookie.com":
	default:
		return ""
	}
	if q := u.Query().Get("v"); q != "" {
		return q
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 {
		switch parts[0] {
		case "shorts", "embed", "live", "v", "watch":
			return parts[1]
		}
	}
	return ""
}

func firstPathSegment(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}
