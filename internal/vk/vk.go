// Package vk extracts stream URLs from the VK Video payload endpoint.
// The site serves a JS shell for its pages, but the video modal the
// page opens behind the scenes is an AJAX call the player makes:
// al_video.php with act=show, which answers JSON carrying direct MP4
// renditions (one url{height} key per height), an HLS master for live
// and adaptive playback, and the caption tracks — no session needed
// for public videos. The response body is windows-1251, not UTF-8,
// which is why this package carries its own decoder: the standard
// library has none, and a dependency for one table would betray the
// zero-dependency rule.
package vk

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/w87x/ydl/internal/download"
	"github.com/w87x/ydl/internal/extract"
	"github.com/w87x/ydl/internal/hls"
)

const (
	apiURL    = "https://vkvideo.ru/al_video.php"
	userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64)"
)

// videoIDRe matches the video id inside a path or a z= share param:
// a signed owner id, an underscore, a numeric video id.
var videoIDRe = regexp.MustCompile(`^(-?\d+)_(\d+)$`)

// zVideoRe digs a video{oid}_{id} reference out of a z= share param.
var zVideoRe = regexp.MustCompile(`video(-?\d+_\d+)`)

// heightKeyRe matches url{height} / cache{height} keys in the player
// params — direct MP4 renditions on modern and older answers.
var heightKeyRe = regexp.MustCompile(`^(?:url|cache)(\d+)$`)

// apiPayload is the outer envelope of the AJAX answer. The payload
// array is heterogeneous by design of the site: a status code first,
// then a stack whose last-but-one element carries the modal options —
// including the player params this extractor reads. The status is an
// int on success ("0") and a string on refusals ("3" login required,
// "8" a message the site formatted), so it is decoded raw and compared
// as text.
type apiPayload struct {
	Payload []json.RawMessage `json:"payload"`
}

// Extractor implements extract.Extractor for VK Video URLs.
type Extractor struct {
	Client *http.Client
}

// New returns a VK extractor with default settings.
func New() *Extractor { return &Extractor{} }

// Suitable claims VK video pages and embeds. Listing pages (/videos…,
// /@channel, /clip…), VK Play (a different platform) and everything
// else stay unclaimed: this extractor resolves single videos only.
func (e *Extractor) Suitable(rawURL string) bool { return videoID(rawURL) != "" }

// videoID digs the {owner}_{video} id out of the URL shapes VK serves:
//
//	vkvideo.ru/video-18403220_456239696        (page; owner may be negative)
//	vk.com/video205387401_165548505             (same, older domain)
//	vkvideo.ru/video_ext.php?oid=-77521&id=…    (embeds)
//	vk.com/videos-77521?z=video-77521_162222515 (share deep links)
//
// The domains come in three spellings (vk.com, vk.ru, vkvideo.ru) with
// mobile and beta prefixes; they all address videos identically.
func videoID(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if !vkHost(host) {
		return ""
	}
	// embeds carry the id split across query params
	if strings.HasPrefix(u.Path, "/video_ext.php") {
		oid := u.Query().Get("oid")
		id := u.Query().Get("id")
		if oid != "" && id != "" && videoIDRe.MatchString(oid+"_"+id) {
			return oid + "_" + id
		}
		return ""
	}
	// share deep links hide the id in the z= param: video{oid}_{id}/…
	if z := u.Query().Get("z"); z != "" {
		if m := zVideoRe.FindStringSubmatch(z); m != nil {
			return m[1]
		}
	}
	// the plain page: /video{oid}_{id} — but not /videos{oid} listing
	// pages, and not /clip{oid}_{id} (a different content type)
	path := strings.Trim(u.Path, "/")
	if strings.HasPrefix(path, "videos") || strings.HasPrefix(path, "clip") {
		return ""
	}
	rest := strings.TrimPrefix(path, "video")
	if rest == path {
		return "" // not a video path at all
	}
	if m := videoIDRe.FindStringSubmatch(rest); m != nil {
		return m[1] + "_" + m[2]
	}
	return ""
}

func vkHost(host string) bool {
	switch host {
	case "vk.com", "www.vk.com", "m.vk.com", "new.vk.com",
		"vk.ru", "www.vk.ru", "vkvideo.ru", "www.vkvideo.ru", "m.vkvideo.ru":
		return true
	}
	return false
}

// Extract calls the payload endpoint and maps its player params onto
// the model: one format per direct MP4 rendition, the HLS master
// enumerated when no direct files exist (live streams), caption
// languages, and the title/author/duration block.
func (e *Extractor) Extract(ctx context.Context, rawURL string) (*extract.Video, error) {
	client := e.Client
	if client == nil {
		client = http.DefaultClient
	}
	id := videoID(rawURL)
	if id == "" {
		return nil, fmt.Errorf("could not find a video id in %s", rawURL)
	}

	form := url.Values{"act": {"show"}, "al": {"1"}, "video": {id}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// the endpoint answers browsers making an AJAX call from its own
	// page; without these two headers the site serves the HTML shell
	req.Header.Set("Referer", apiURL)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vk api: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vk api: status %s for %s", resp.Status, id)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	// the site answers windows-1251; the model speaks UTF-8
	body = cp1251ToUTF8(body)

	var env apiPayload
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("parsing vk api response: %w", err)
	}
	if len(env.Payload) < 2 {
		return nil, fmt.Errorf("vk api response for %s has no payload", id)
	}
	// the status is an int on success (0) and a quoted string on
	// refusals ("3" wants a login, "8" carries a formatted message);
	// comparing the raw token as text covers both spellings
	status := strings.Trim(string(env.Payload[0]), `" `)
	if status != "0" {
		if status == "8" {
			var msg []string
			if json.Unmarshal(env.Payload[1], &msg) == nil && len(msg) > 0 {
				// the message arrives wrapped in <!> markers
				return nil, fmt.Errorf("vk: %s", strings.Trim(msg[0], "<!> "))
			}
		}
		return nil, fmt.Errorf("vk video %s is not available without a login (status %s)", id, status)
	}

	var stack []json.RawMessage
	if err := json.Unmarshal(env.Payload[1], &stack); err != nil || len(stack) < 5 {
		return nil, fmt.Errorf("vk api response for %s has an unexpected shape", id)
	}
	var opts struct {
		MVData struct {
			Title string `json:"title"`
			Desc  string `json:"desc"`
		} `json:"mvData"`
		Player struct {
			Params []map[string]json.RawMessage `json:"params"`
		} `json:"player"`
	}
	if err := json.Unmarshal(stack[4], &opts); err != nil || len(opts.Player.Params) == 0 {
		return nil, fmt.Errorf("vk api response for %s carries no player", id)
	}
	raw := opts.Player.Params[0]

	getStr := func(key string) string {
		var s string
		if v, ok := raw[key]; ok {
			_ = json.Unmarshal(v, &s)
		}
		return s
	}
	getInt := func(key string) int64 {
		var n int64
		if v, ok := raw[key]; ok {
			_ = json.Unmarshal(v, &n)
		}
		return n
	}

	title := getStr("md_title")
	if title == "" {
		title = opts.MVData.Title
	}
	v := &extract.Video{
		ID:          id,
		Title:       title,
		Description: stripTags(opts.MVData.Desc),
		Uploader:    getStr("md_author"),
		DurationSec: getInt("duration"),
		IsLive:      getInt("live") == 2,
		WebpageURL:  "https://vkvideo.ru/video" + id,
	}
	var subs []struct {
		URL  string `json:"url"`
		Lang string `json:"lang"`
	}
	if sraw, ok := raw["subs"]; ok {
		_ = json.Unmarshal(sraw, &subs)
	}
	for _, s := range subs {
		if s.Lang != "" {
			v.Subtitles = append(v.Subtitles, s.Lang)
		}
	}

	// Direct MP4 renditions: url{height} on modern answers, cache{height}
	// on older ones. Both are complete files — the cheapest download a
	// site can offer.
	for key, val := range raw {
		var link string
		if err := json.Unmarshal(val, &link); err != nil || link == "" {
			continue
		}
		m := heightKeyRe.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		height, _ := strconv.Atoi(m[1])
		link = absolutize(link)
		if link == "" {
			continue
		}
		v.Formats = append(v.Formats, extract.Format{
			FormatID: fmt.Sprintf("mp4-%d", height),
			Ext:      "mp4",
			URL:      link,
			Height:   height,
			VCodec:   "video",
			ACodec:   "audio",
			Protocol: extract.ProtocolHTTP,
			Note:     fmt.Sprintf("MP4 %dp", height),
		})
	}

	// Live streams (and rare uploads) serve no direct files; the HLS
	// master carries the renditions instead. Variant URIs are relative
	// to the master, so they are resolved here — a format URL that is
	// not absolute cannot be fetched.
	if len(v.Formats) == 0 {
		master := absolutize(getStr("hls"))
		if master != "" {
			data, err := download.Fetch(ctx, client, master)
			if err != nil {
				return nil, fmt.Errorf("fetching the vk stream manifest: %w", err)
			}
			parsed, err := hls.ParseMaster(data)
			if err != nil {
				return nil, fmt.Errorf("parsing the vk stream manifest: %w", err)
			}
			base, _ := url.Parse(master)
			for _, variant := range parsed.Variants {
				uri := variant.URI
				if base != nil {
					if ref, rerr := base.Parse(uri); rerr == nil && ref.IsAbs() {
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
	}

	if len(v.Formats) == 0 {
		return nil, fmt.Errorf("vk video %s exposes no downloadable stream — it may be private, DRM-protected or removed", id)
	}
	return v, nil
}

// absolutize upgrades protocol-relative links (//host/…) to https and
// rejects anything that is not an http(s) URL; VK also hands out rtmp
// links for some live streams, which the engines here cannot fetch.
func absolutize(link string) string {
	switch {
	case strings.HasPrefix(link, "https://"), strings.HasPrefix(link, "http://"):
		return link
	case strings.HasPrefix(link, "//"):
		return "https:" + link
	default:
		return ""
	}
}

// stripTags removes HTML from the description the site formats, because
// a description full of markup and tracking redirects is noise, not
// text. Entities are unescaped too — a description that opens with
// &#128240; has not really been read.
func stripTags(s string) string {
	if !strings.Contains(s, "<") && !strings.Contains(s, "&") {
		return s
	}
	var b strings.Builder
	depth := 0
	ent := false
	var entBuf strings.Builder
	flushEnt := func() {
		b.WriteString(unescapeEntity(entBuf.String()))
		entBuf.Reset()
	}
	for _, r := range s {
		switch {
		case ent:
			if r == ';' {
				ent = false
				flushEnt()
			} else {
				entBuf.WriteRune(r)
			}
		case r == '<':
			depth++
		case r == '>':
			if depth > 0 {
				depth--
			}
		case r == '&' && depth == 0:
			ent = true
		case depth == 0:
			b.WriteRune(r)
		}
	}
	if ent {
		flushEnt() // an unterminated entity is still text, of a sort
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// unescapeEntity resolves the entities VK descriptions actually carry:
// numeric decimal and hex code points, plus the handful of named ones
// HTML mandates. Unknown names pass through untouched — visible junk
// beats silent data loss.
func unescapeEntity(e string) string {
	switch e {
	case "amp":
		return "&"
	case "lt":
		return "<"
	case "gt":
		return ">"
	case "quot":
		return "\""
	case "nbsp":
		return " "
	}
	if strings.HasPrefix(e, "#") {
		digits := e[1:]
		base := 10
		if len(digits) > 1 && (digits[0] == 'x' || digits[0] == 'X') {
			digits, base = digits[1:], 16
		}
		if n, err := strconv.ParseInt(digits, base, 32); err == nil && n > 0 {
			return string(rune(n))
		}
	}
	return "&" + e + ";"
}

// cp1251ToUTF8 converts a windows-1251 byte slice to UTF-8. Bytes below
// 0x80 are ASCII and pass through; the upper half maps through a fixed
// table. Invalid positions map to U+FFFD, the honest replacement.
func cp1251ToUTF8(b []byte) []byte {
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		if c < 0x80 {
			out = append(out, c)
			continue
		}
		r := cp1251[c-0x80]
		if r == 0 {
			r = 0xFFFD
		}
		out = appendRune(out, r)
	}
	return out
}

func appendRune(b []byte, r rune) []byte {
	switch {
	case r < 0x80:
		return append(b, byte(r))
	case r < 0x800:
		return append(b, byte(0xC0|r>>6), byte(0x80|r&0x3F))
	default:
		return append(b, byte(0xE0|r>>12), byte(0x80|r>>6&0x3F), byte(0x80|r&0x3F))
	}
}

// cp1251 maps bytes 0x80-0xFF onto their unicode code points, generated
// from the encoding tables — windows-1251 is Cyrillic-first (Ђ at 0x80),
// unlike its Latin cousin cp1252, so the layout cannot be written from
// memory. 0x98 is officially undefined and stays 0 so the caller
// substitutes the replacement character.
var cp1251 = [128]rune{
	0x0402, 0x0403, 0x201A, 0x0453, 0x201E, 0x2026, 0x2020, 0x2021,
	0x20AC, 0x2030, 0x0409, 0x2039, 0x040A, 0x040C, 0x040B, 0x040F,
	0x0452, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x0000, 0x2122, 0x0459, 0x203A, 0x045A, 0x045C, 0x045B, 0x045F,
	0x00A0, 0x040E, 0x045E, 0x0408, 0x00A4, 0x0490, 0x00A6, 0x00A7,
	0x0401, 0x00A9, 0x0404, 0x00AB, 0x00AC, 0x00AD, 0x00AE, 0x0407,
	0x00B0, 0x00B1, 0x0406, 0x0456, 0x0491, 0x00B5, 0x00B6, 0x00B7,
	0x0451, 0x2116, 0x0454, 0x00BB, 0x0458, 0x0405, 0x0455, 0x0457,
	0x0410, 0x0411, 0x0412, 0x0413, 0x0414, 0x0415, 0x0416, 0x0417,
	0x0418, 0x0419, 0x041A, 0x041B, 0x041C, 0x041D, 0x041E, 0x041F,
	0x0420, 0x0421, 0x0422, 0x0423, 0x0424, 0x0425, 0x0426, 0x0427,
	0x0428, 0x0429, 0x042A, 0x042B, 0x042C, 0x042D, 0x042E, 0x042F,
	0x0430, 0x0431, 0x0432, 0x0433, 0x0434, 0x0435, 0x0436, 0x0437,
	0x0438, 0x0439, 0x043A, 0x043B, 0x043C, 0x043D, 0x043E, 0x043F,
	0x0440, 0x0441, 0x0442, 0x0443, 0x0444, 0x0445, 0x0446, 0x0447,
	0x0448, 0x0449, 0x044A, 0x044B, 0x044C, 0x044D, 0x044E, 0x044F,
}
