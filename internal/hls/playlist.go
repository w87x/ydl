package hls

// playlist.go: a hand-written m3u8 parser. The HLS playlist format is
// small enough that parsing it directly is cheaper and more transparent
// than pulling in a dependency — and writing it line by line means the
// engine knows exactly which tags it supports and which it refuses.

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Variant is one rendition choice in a master playlist.
type Variant struct {
	Bandwidth int
	Width     int
	Height    int
	Codecs    string
	URI       string
}

// MasterPlaylist lists the variants a master playlist offers.
type MasterPlaylist struct {
	Variants []Variant
}

// Key carries the EXT-X-KEY state that applies to the segments that
// follow it. Method NONE is represented by a nil key.
type Key struct {
	Method string
	URI    string
	IV     []byte // explicit IV from the playlist, nil when absent
}

// Segment is one media chunk plus the state needed to fetch and decode it.
type Segment struct {
	URI      string
	Duration float64
	Seq      int64
	Offset   int64 // byte range start, -1 when not a ranged segment
	Length   int64 // byte range length, -1 when not a ranged segment
	Key      *Key
}

// MediaPlaylist is a parsed media playlist.
type MediaPlaylist struct {
	TargetDuration float64
	Segments       []Segment
	Live           bool
}

// ParseMaster parses a master playlist. It returns an error when the text
// is not a master playlist so the caller can route to ParseMedia.
func ParseMaster(data []byte) (*MasterPlaylist, error) {
	if !IsMaster(data) {
		return nil, fmt.Errorf("not a master playlist")
	}
	mp := &MasterPlaylist{}
	var pending *Variant
	for _, line := range splitLines(data) {
		if pending != nil {
			if !strings.HasPrefix(line, "#") && line != "" {
				pending.URI = line
				mp.Variants = append(mp.Variants, *pending)
				pending = nil
				continue
			}
			return nil, fmt.Errorf("EXT-X-STREAM-INF without a following URI")
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			attrs := parseAttrs(line[len("#EXT-X-STREAM-INF:"):])
			v := &Variant{}
			if bw, ok := attrs["BANDWIDTH"]; ok {
				v.Bandwidth, _ = strconv.Atoi(bw)
			}
			if res, ok := attrs["RESOLUTION"]; ok {
				fmt.Sscanf(res, "%dx%d", &v.Width, &v.Height)
			}
			v.Codecs = attrs["CODECS"]
			pending = v
		}
	}
	if pending != nil {
		return nil, fmt.Errorf("EXT-X-STREAM-INF without a following URI")
	}
	return mp, nil
}

// ParseMedia parses a media playlist. A missing EXT-X-ENDLIST means the
// playlist is live and still growing — reported as Live so the engine can
// refuse rather than download forever.
func ParseMedia(data []byte) (*MediaPlaylist, error) {
	mp := &MediaPlaylist{Live: true}
	var (
		key      *Key
		seg      *Segment
		seq      int64
		nextByte int64 = -1
	)
	commit := func() {
		if seg == nil {
			return
		}
		seg.Key = key
		seg.Seq = seq
		if seg.Offset == -1 {
			seg.Offset = nextByte
		}
		if seg.Offset >= 0 && seg.Length > 0 {
			nextByte = seg.Offset + seg.Length
		}
		mp.Segments = append(mp.Segments, *seg)
		seq++
		seg = nil
	}
	for _, line := range splitLines(data) {
		switch {
		case line == "" || strings.HasPrefix(line, "#EXT-X-"):
			if strings.HasPrefix(line, "#EXT-X-ENDLIST") {
				mp.Live = false
			} else if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
				n, err := strconv.ParseInt(strings.TrimSpace(line[len("#EXT-X-MEDIA-SEQUENCE:"):]), 10, 64)
				if err == nil {
					seq = n
				}
			} else if strings.HasPrefix(line, "#EXT-X-KEY:") {
				attrs := parseAttrs(line[len("#EXT-X-KEY:"):])
				method := attrs["METHOD"]
				if method == "NONE" {
					key = nil
				} else {
					k := &Key{Method: method, URI: attrs["URI"]}
					if iv, ok := attrs["IV"]; ok {
						k.IV = parseIV(iv)
					}
					key = k
				}
			} else if strings.HasPrefix(line, "#EXT-X-BYTERANGE:") {
				br := line[len("#EXT-X-BYTERANGE:"):]
				var length, offset int64 = -1, -1
				if idx := strings.IndexByte(br, '@'); idx >= 0 {
					offset, _ = strconv.ParseInt(br[idx+1:], 10, 64)
					br = br[:idx]
				}
				length, _ = strconv.ParseInt(strings.TrimSpace(br), 10, 64)
				if seg == nil {
					seg = &Segment{Offset: -1, Length: -1}
				}
				seg.Length = length
				seg.Offset = offset
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			if seg == nil {
				seg = &Segment{Offset: -1, Length: -1}
			}
			d, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(line[len("#EXTINF:"):]), ","), 64)
			if err == nil {
				seg.Duration = d
			}
		case strings.HasPrefix(line, "#"):
			// any other tag is ignored — unknown tags must not break
			// parsing, the spec forbids that
		default:
			if seg == nil {
				seg = &Segment{Offset: -1, Length: -1}
			}
			seg.URI = line
			commit()
		}
	}
	commit()
	return mp, nil
}

// IsMaster reports whether the playlist text is a master playlist.
func IsMaster(data []byte) bool {
	for _, line := range splitLines(data) {
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF") {
			return true
		}
	}
	return false
}

// splitLines trims the trailing CR of CRLF files and drops empty lines.
func splitLines(data []byte) []string {
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// parseAttrs splits an HLS attribute list. Commals inside quoted values
// (CODECS="avc1.42E01E, mp4a.40.2") make naive splitting wrong, so the
// scanner tracks whether it is inside quotes.
func parseAttrs(s string) map[string]string {
	attrs := map[string]string{}
	var key, val strings.Builder
	inQuotes := false
	inValue := false
	flush := func() {
		if key.Len() > 0 {
			attrs[key.String()] = strings.Trim(val.String(), `"`)
		}
		key.Reset()
		val.Reset()
		inValue = false
	}
	for _, r := range s {
		switch {
		case r == '"':
			inQuotes = !inQuotes
			val.WriteRune(r)
		case r == '=' && !inQuotes && !inValue:
			inValue = true
		case r == ',' && !inQuotes:
			flush()
		default:
			if inValue {
				val.WriteRune(r)
			} else {
				key.WriteRune(r)
			}
		}
	}
	flush()
	return attrs
}

// parseIV turns a playlist IV attribute (a 0x-prefixed hex string) into
// 16 big-endian bytes. Anything unparseable yields nil, which the engine
// interprets as derive-the-IV-from-the-sequence-number.
func parseIV(s string) []byte {
	s = strings.TrimPrefix(strings.TrimSpace(s), "0x")
	iv := make([]byte, 16)
	b, err := hex.DecodeString(s)
	if err != nil || len(b) > 16 {
		return nil
	}
	copy(iv[16-len(b):], b)
	return iv
}
