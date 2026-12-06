// Package dash is the native DASH engine: an encoding/xml MPD parser and
// a concurrent, order-preserving segment downloader for static profiles.
// No external processes, no ffmpeg.
package dash

import (
	"encoding/xml"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// MPD is the manifest root. Only static profiles are supported; a dynamic
// MPD describes a live window that keeps moving, and pretending to
// download it would be a lie.
type MPD struct {
	Type                      string   `xml:"type,attr"`
	MediaPresentationDuration string   `xml:"mediaPresentationDuration,attr"`
	Periods                   []Period `xml:"Period"`
}

// Period groups adaptation sets; v0.1 uses the first period, which is
// where the content lives in every static manifest seen in the wild.
type Period struct {
	ID             string          `xml:"id,attr"`
	Duration       string          `xml:"duration,attr"`
	AdaptationSets []AdaptationSet `xml:"AdaptationSet"`
}

type AdaptationSet struct {
	ContentType     string           `xml:"contentType,attr"`
	MimeType        string           `xml:"mimeType,attr"`
	Representations []Representation `xml:"Representation"`
}

// Representation is one rendition of one adaptation set.
type Representation struct {
	ID              string           `xml:"id,attr"`
	Bandwidth       int64            `xml:"bandwidth,attr"`
	Width           int              `xml:"width,attr"`
	Height          int              `xml:"height,attr"`
	MimeType        string           `xml:"mimeType,attr"`
	Codecs          string           `xml:"codecs,attr"`
	BaseURL         string           `xml:"BaseURL"`
	SegmentTemplate *SegmentTemplate `xml:"SegmentTemplate"`
	SegmentList     *SegmentList     `xml:"SegmentList"`
}

// SegmentTemplate addresses segments through URL templates with
// $RepresentationID$, $Bandwidth$, $Number$ and $Time$ variables.
type SegmentTemplate struct {
	Media           string           `xml:"media,attr"`
	Initialization  string           `xml:"initialization,attr"`
	Duration        int64            `xml:"duration,attr"`
	Timescale       int64            `xml:"timescale,attr"`
	StartNumber     int64            `xml:"startNumber,attr"`
	SegmentTimeline *SegmentTimeline `xml:"SegmentTimeline"`
}

// SegmentTimeline enumerates segment boundaries with repeat counts.
type SegmentTimeline struct {
	Entries []STEntry `xml:"S"`
}

// STEntry is one S element: start time t, duration d, repeat r.
type STEntry struct {
	T int64 `xml:"t,attr"`
	D int64 `xml:"d,attr"`
	R int64 `xml:"r,attr"`
}

// SegmentList is the older explicit-addressing style.
type SegmentList struct {
	Duration       int64        `xml:"duration,attr"`
	Timescale      int64        `xml:"timescale,attr"`
	Initialization InitURL      `xml:"Initialization"`
	SegmentURLs    []SegmentURL `xml:"SegmentURL"`
}

type InitURL struct {
	SourceURL string `xml:"sourceURL,attr"`
}

type SegmentURL struct {
	Media string `xml:"media,attr"`
}

// ParseMPD decodes a manifest.
func ParseMPD(data []byte) (*MPD, error) {
	var m MPD
	if err := xml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing MPD: %w", err)
	}
	return &m, nil
}

// FindRepresentation locates a representation by id in the first period.
func (m *MPD) FindRepresentation(id string) (*Representation, *AdaptationSet, bool) {
	for pi := range m.Periods {
		for ai := range m.Periods[pi].AdaptationSets {
			for ri := range m.Periods[pi].AdaptationSets[ai].Representations {
				rep := &m.Periods[pi].AdaptationSets[ai].Representations[ri]
				if rep.ID == id {
					return rep, &m.Periods[pi].AdaptationSets[ai], true
				}
			}
		}
	}
	return nil, nil, false
}

// AllRepresentations walks every adaptation set of the first period.
func (m *MPD) AllRepresentations() []*Representation {
	var reps []*Representation
	for pi := range m.Periods {
		for ai := range m.Periods[pi].AdaptationSets {
			for ri := range m.Periods[pi].AdaptationSets[ai].Representations {
				reps = append(reps, &m.Periods[pi].AdaptationSets[ai].Representations[ri])
			}
		}
	}
	return reps
}

// DurationSeconds returns the presentation duration in seconds,
// preferring the MPD attribute and falling back to the first period.
func (m *MPD) DurationSeconds() (float64, bool) {
	if d, ok := parseISODuration(m.MediaPresentationDuration); ok {
		return d, true
	}
	if len(m.Periods) > 0 {
		return parseISODuration(m.Periods[0].Duration)
	}
	return 0, false
}

// templateVar matches $RepresentationID$, $Number$, $Time$, $Bandwidth$
// with an optional printf-style width like %06d.
var templateVar = regexp.MustCompile(`\$(RepresentationID|Bandwidth|Number|Time)(%0(\d+)d)?\$`)

// ExpandTemplate substitutes the DASH template variables for one segment.
func ExpandTemplate(tmpl, repID string, bandwidth, number, time int64) string {
	return templateVar.ReplaceAllStringFunc(tmpl, func(m string) string {
		sub := templateVar.FindStringSubmatch(m)
		var val int64
		switch sub[1] {
		case "RepresentationID":
			return repID
		case "Bandwidth":
			val = bandwidth
		case "Number":
			val = number
		case "Time":
			val = time
		}
		if sub[2] != "" {
			width, _ := strconv.Atoi(sub[3])
			return fmt.Sprintf("%0*d", width, val)
		}
		return strconv.FormatInt(val, 10)
	})
}

// Segment is one addressable media chunk.
type Segment struct {
	URL string
	// IsInit marks initialization segments that must precede the rest.
	IsInit bool
}

// SegmentURLs resolves every segment URL of a representation:
// the initialization segment (when addressed by template) followed by
// the media segments, in order. It works off SegmentTemplate (with or
// without a timeline) and SegmentList, the three addressing styles that
// matter in practice.
func SegmentURLs(rep *Representation, presentationSec float64) ([]Segment, error) {
	switch {
	case rep.SegmentList != nil:
		var segs []Segment
		if rep.SegmentList.Initialization.SourceURL != "" {
			segs = append(segs, Segment{URL: rep.SegmentList.Initialization.SourceURL, IsInit: true})
		}
		for _, su := range rep.SegmentList.SegmentURLs {
			segs = append(segs, Segment{URL: su.Media})
		}
		if len(segs) == 0 {
			return nil, fmt.Errorf("representation %s: empty SegmentList", rep.ID)
		}
		return segs, nil

	case rep.SegmentTemplate != nil && rep.SegmentTemplate.Media != "":
		st := rep.SegmentTemplate
		timescale := st.Timescale
		if timescale <= 0 {
			timescale = 1
		}
		startNumber := st.StartNumber
		if startNumber <= 0 {
			startNumber = 1
		}
		var segs []Segment
		if st.Initialization != "" {
			segs = append(segs, Segment{
				URL:    ExpandTemplate(st.Initialization, rep.ID, rep.Bandwidth, 0, 0),
				IsInit: true,
			})
		}

		push := func(number, time int64) {
			segs = append(segs, Segment{
				URL: ExpandTemplate(st.Media, rep.ID, rep.Bandwidth, number, time),
			})
		}

		if st.SegmentTimeline != nil {
			number := startNumber
			var cursor int64
			for _, e := range st.SegmentTimeline.Entries {
				t := e.T
				if t == 0 && cursor > 0 {
					t = cursor
				}
				repeats := e.R
				if repeats < 0 {
					// an open-ended repeat only ends at the period
					// boundary; bound it by the presentation duration
					// or refuse to invent segments
					if st.Duration > 0 || e.D > 0 {
						d := e.D
						if d == 0 {
							d = st.Duration
						}
						if d > 0 && presentationSec > 0 {
							total := int64(presentationSec * float64(timescale))
							repeats = (total - t) / d
							if repeats < 0 {
								repeats = 0
							}
						} else {
							repeats = 0
						}
					} else {
						repeats = 0
					}
				}
				for i := int64(0); i <= repeats; i++ {
					push(number, t)
					number++
					t += e.D
				}
				cursor = t
			}
			return segs, nil
		}

		// fixed-duration addressing: the count falls out of the
		// presentation duration and the per-segment duration
		if st.Duration <= 0 {
			return nil, fmt.Errorf("representation %s: SegmentTemplate without a timeline needs a duration", rep.ID)
		}
		if presentationSec <= 0 {
			return nil, fmt.Errorf("representation %s: cannot count segments without a presentation duration", rep.ID)
		}
		total := int64(presentationSec * float64(timescale))
		count := (total + st.Duration - 1) / st.Duration
		for i := int64(0); i < count; i++ {
			push(startNumber+i, i*st.Duration)
		}
		return segs, nil

	case rep.BaseURL != "":
		// single-file representation addressed entirely by BaseURL
		return []Segment{{URL: rep.BaseURL}}, nil

	default:
		return nil, fmt.Errorf("representation %s: no addressing style found (template, list or base URL)", rep.ID)
	}
}

// parseISODuration accepts the PT#H#M#.#S shapes MPDs use, plus a P#D
// days prefix. Every time component is optional, because encoders emit
// whatever subset they feel like.
func parseISODuration(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	if !strings.HasPrefix(s, "P") {
		return 0, false
	}
	body := s[1:]
	idx := strings.IndexByte(body, 'T')
	if idx < 0 {
		// a date-only duration: P#D
		if !strings.HasSuffix(body, "D") || body == "D" {
			return 0, false
		}
		d, err := strconv.ParseFloat(strings.TrimSuffix(body, "D"), 64)
		if err != nil {
			return 0, false
		}
		if neg {
			d = -d
		}
		return d * 86400, true
	}

	var total float64
	if dayPart := body[:idx]; dayPart != "" {
		d, err := strconv.ParseFloat(strings.TrimSuffix(dayPart, "D"), 64)
		if err != nil {
			return 0, false
		}
		total += d * 86400
	}
	timePart := body[idx+1:]
	if timePart == "" {
		return 0, false
	}
	var num strings.Builder
	for _, r := range timePart {
		switch {
		case (r >= '0' && r <= '9') || r == '.':
			num.WriteRune(r)
		case r == 'H' || r == 'M' || r == 'S':
			v, err := strconv.ParseFloat(num.String(), 64)
			if err != nil {
				return 0, false
			}
			switch r {
			case 'H':
				total += v * 3600
			case 'M':
				total += v * 60
			case 'S':
				total += v
			}
			num.Reset()
		default:
			return 0, false
		}
	}
	if num.Len() > 0 {
		return 0, false // a number without a trailing unit
	}
	if neg {
		total = -total
	}
	return total, true
}
