package extract

// Selection is where quality policy lives — the part of youtube-dl people
// actually mean when they say just give me 720p. One function, three
// rules, no site-specific knowledge:
//
//  1. a muxed format wins when one fits the cap, because one file is
//     always simpler than two;
//  2. otherwise the best video-only pairs with the best audio-only,
//     which is how adaptive streams are meant to be consumed;
//  3. --audio wants the best audio-only format, period.

import "fmt"

// Request describes what the caller wants out of a format list.
type Request struct {
	// QualityCap is the maximum video height in pixels, 0 for no cap.
	QualityCap int
	// AudioOnly asks for the best audio-only format.
	AudioOnly bool
	// FormatID pins one explicit format by ID when non-empty.
	FormatID string
}

// Pick returns the formats to download: one entry for a muxed or
// audio-only result, two entries (video, then audio) for an adaptive pair.
func Pick(formats []Format, req Request) ([]Format, error) {
	if req.FormatID != "" {
		for _, f := range formats {
			if f.FormatID == req.FormatID {
				return []Format{f}, nil
			}
		}
		return nil, fmt.Errorf("no format with id %s", req.FormatID)
	}

	if req.AudioOnly {
		if f := bestAudio(formats); f != nil {
			return []Format{*f}, nil
		}
		return nil, fmt.Errorf("no audio-only format available")
	}

	if best := bestMuxed(formats, req.QualityCap); best != nil {
		return []Format{*best}, nil
	}
	if v := bestVideoOnly(formats, req.QualityCap); v != nil {
		if a := bestAudio(formats); a != nil {
			return []Format{*v, *a}, nil
		}
		// some catalogs ship video with no separate audio track at all;
		// the video alone is still the honest answer
		return []Format{*v}, nil
	}
	if f := bestAudio(formats); f != nil {
		return []Format{*f}, nil
	}
	return nil, fmt.Errorf("no downloadable format found")
}

// bestMuxed returns the tallest muxed format under the cap, 0 meaning no
// cap. FPS then Filesize break height ties, since a taller frame is
// usually worth more than a fatter file at the same height.
func bestMuxed(formats []Format, cap int) *Format {
	var best *Format
	for i := range formats {
		f := &formats[i]
		if !f.Muxed() || f.URL == "" {
			continue
		}
		if cap > 0 && f.Height > cap {
			continue
		}
		if betterVideo(best, f) {
			best = f
		}
	}
	return best
}

func bestVideoOnly(formats []Format, cap int) *Format {
	var best *Format
	for i := range formats {
		f := &formats[i]
		if !f.VideoOnly() || f.URL == "" {
			continue
		}
		if cap > 0 && f.Height > cap {
			continue
		}
		if betterVideo(best, f) {
			best = f
		}
	}
	return best
}

// bestAudio ranks by Filesize: for audio-only renditions the byte count is
// a direct stand-in for bitrate, and we do not pretend to know more.
func bestAudio(formats []Format) *Format {
	var best *Format
	for i := range formats {
		f := &formats[i]
		if !f.AudioOnly() || f.URL == "" {
			continue
		}
		if best == nil || f.Filesize > best.Filesize {
			best = f
		}
	}
	return best
}

func betterVideo(best, f *Format) bool {
	if best == nil {
		return true
	}
	if f.Height != best.Height {
		return f.Height > best.Height
	}
	if f.FPS != best.FPS {
		return f.FPS > best.FPS
	}
	return f.Filesize > best.Filesize
}
