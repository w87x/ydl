// init.go: the fragmented-MP4 init segment. A fragmented stream opens
// with ftyp + moov where the moov carries an mvex (movie extends) box
// instead of full sample tables — that mvex is the marker separating
// fragmented from progressive MP4, and it is the difference between a
// stream the native remuxer can merge and one it must leave alone.
package mp4

import (
	"fmt"
	"io"
	"os"
)

// initSegment is the parsed head of one fragmented MP4 track file: the
// file type box, the movie box describing exactly one track, and the
// stream offset where the fragments begin. Offsets inside moovPayload
// refer to that slice; see Box.Offset for how in-place patching works.
type initSegment struct {
	ftypPayload []byte
	moovPayload []byte
	mvhd        Box
	trak        Box
	trex        Box
	trackID     uint32
	timescale   uint32
	// end is the absolute stream offset of the first fragment box —
	// the fallback anchor for trun data offsets in streams that
	// specify neither base-data-offset nor default-base-is-moof.
	end int64
}

// fragmentBoxes are the box types that mark the end of the init
// segment. Everything from the first of these onward is fragment data.
var fragmentBoxes = map[string]bool{
	"moof": true,
	"mdat": true,
	"styp": true,
}

// maxInitBox bounds how much of any single init box ydl is willing to
// buffer. Real init segments are kilobytes; a size in gigabytes is a
// corrupt stream, not a download.
const maxInitBox = 64 << 20

// ReadInit consumes the init segment from rs and leaves rs positioned
// at the first fragment box. It demands exactly one track — the muxer
// merges a video file and an audio file, and a multi-track input would
// mean guessing which trak to keep, which is not a guess worth making.
func ReadInit(rs io.ReadSeeker) (*initSegment, error) {
	init := &initSegment{}
	var sawFTYP, sawMoov bool
	for {
		boxStart, err := rs.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		typ, size, _, err := nextBoxHeader(rs)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if fragmentBoxes[typ] {
			// hand the fragment back to the caller, header unread
			if _, err := rs.Seek(boxStart, io.SeekStart); err != nil {
				return nil, err
			}
			break
		}
		if size-headerLen > maxInitBox {
			return nil, fmt.Errorf("box %q in the init segment is %d bytes — refusing", typ, size)
		}
		payload := make([]byte, size-headerLen)
		if _, err := io.ReadFull(rs, payload); err != nil {
			return nil, fmt.Errorf("reading %s box: %w", typ, err)
		}
		switch typ {
		case "ftyp":
			if sawFTYP {
				return nil, fmt.Errorf("two ftyp boxes in the init segment")
			}
			sawFTYP = true
			init.ftypPayload = payload
		case "moov":
			if sawMoov {
				return nil, fmt.Errorf("two moov boxes in the init segment")
			}
			sawMoov = true
			init.moovPayload = payload
		default:
			// free, skip, sidx, pdin and friends are dropped: none
			// describe the track, and sidx offsets would be lies
			// after remuxing anyway
		}
	}
	if !sawFTYP || !sawMoov {
		return nil, fmt.Errorf("init segment is missing ftyp or moov — not an MP4 stream")
	}
	end, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	init.end = end

	if err := init.parseMoov(); err != nil {
		return nil, err
	}
	return init, nil
}

// nextBoxHeader reads one box header and returns its type, full size
// and header length, leaving the reader positioned after the header.
// The header length distinguishes boxes that used the 64-bit extended
// size, which matters when computing payload offsets.
func nextBoxHeader(r io.Reader) (string, int64, int64, error) {
	head := make([]byte, headerLen)
	if _, err := io.ReadFull(r, head); err != nil {
		return "", 0, 0, err
	}
	size := int64(beU32(head))
	typ := string(head[4:8])
	hdrLen := int64(headerLen)
	if size == 1 {
		ext := make([]byte, 8)
		if _, err := io.ReadFull(r, ext); err != nil {
			return "", 0, 0, err
		}
		size = int64(beU64(ext))
		hdrLen = extendedHeaderLen
	}
	if size < hdrLen {
		return "", 0, 0, fmt.Errorf("box %q has size %d below its header", typ, size)
	}
	return typ, size, hdrLen, nil
}

// parseMoov digs the one-track skeleton out of the movie box: the mvhd
// (patched later with a fresh next-track id), the trak (its tkhd track
// id and mdhd timescale), and the mvex trex carrying the track defaults
// every fragment inherits.
func (init *initSegment) parseMoov() error {
	boxes, err := Children(init.moovPayload)
	if err != nil {
		return fmt.Errorf("parsing moov: %w", err)
	}
	var trex Box
	var haveMVHD, haveMVEX bool
	for _, b := range boxes {
		switch b.Type {
		case "mvhd":
			init.mvhd = b
			haveMVHD = true
		case "trak":
			if init.trak.Size != 0 {
				return fmt.Errorf("moov has more than one trak — the remuxer merges single-track files only")
			}
			init.trak = b
		case "mvex":
			haveMVEX = true
			trexBoxes, err := Children(b.Payload)
			if err != nil {
				return fmt.Errorf("parsing mvex: %w", err)
			}
			for _, t := range trexBoxes {
				if t.Type == "trex" {
					// normalize the offset into moov-payload space so
					// RawBox(moovPayload, trex) returns the real bytes
					t.Offset += b.Offset + headerLen
					trex = t
				}
			}
		}
	}
	if !haveMVHD || init.trak.Size == 0 {
		return fmt.Errorf("moov is missing mvhd or trak")
	}
	// no mvex means a progressive MP4: sample data lives in stbl
	// tables and one big mdat, which this muxer does not attempt
	if !haveMVEX || trex.Size == 0 {
		return fmt.Errorf("moov has no mvex/trex — not a fragmented MP4")
	}
	init.trex = trex

	id, err := trackIDOfTkhd(init.trak)
	if err != nil {
		return err
	}
	init.trackID = id

	ts, err := timescaleOfTrak(init.trak)
	if err != nil {
		return err
	}
	init.timescale = ts

	// the trex must describe the same track the tkhd names, or the
	// fragment defaults would attach to the wrong movie
	if trexTrackID(trex) != id {
		return fmt.Errorf("trex track id %d does not match tkhd track id %d", trexTrackID(trex), id)
	}
	return nil
}

// trackIDOfTkhd reads the track id from a tkhd box. The field sits
// after version/flags, creation and modification times — 32-bit times
// in version 0, 64-bit in version 1 — so the version decides the
// offset. The payload slice is a view into the moov buffer, so the
// muxer patches the same bytes through tkhdTrackIDField.
func trackIDOfTkhd(trak Box) (uint32, error) {
	f, err := tkhdTrackIDField(trak)
	if err != nil {
		return 0, err
	}
	return beU32(f), nil
}

// tkhdTrackIDField returns the live track id bytes of a trak, shared
// with the moov buffer the trak was parsed from.
func tkhdTrackIDField(trak Box) ([]byte, error) {
	tkhd, ok := Child(trak.Payload, "tkhd")
	if !ok {
		return nil, fmt.Errorf("trak has no tkhd")
	}
	version, _ := fullbox(tkhd.Payload)
	off := 12 // version 0: ver/flags + two 32-bit timestamps
	if version == 1 {
		off = 20 // two 64-bit timestamps instead
	}
	if off+4 > len(tkhd.Payload) {
		return nil, fmt.Errorf("tkhd is too short for a track id")
	}
	return tkhd.Payload[off : off+4], nil
}

// timescaleOfTrak digs into mdia/mdhd for the track timescale. Decode
// times in tfdt and durations in trun live in this timescale, so the
// muxer needs it to compare fragments across two tracks fairly.
func timescaleOfTrak(trak Box) (uint32, error) {
	mdia, ok := Child(trak.Payload, "mdia")
	if !ok {
		return 0, fmt.Errorf("trak has no mdia")
	}
	mdhd, ok := Child(mdia.Payload, "mdhd")
	if !ok {
		return 0, fmt.Errorf("mdia has no mdhd")
	}
	version, _ := fullbox(mdhd.Payload)
	off := 12 // version 0: ver/flags + two 32-bit timestamps, then timescale
	if version == 1 {
		off = 20
	}
	if off+4 > len(mdhd.Payload) {
		return 0, fmt.Errorf("mdhd is too short for a timescale")
	}
	return beU32(mdhd.Payload[off : off+4]), nil
}

// trexTrackID reads the track id from a trex box: version/flags then
// track_ID, always in that order.
func trexTrackID(trex Box) uint32 {
	return beU32(trex.Payload[4:8])
}

// IsFragmentedMP4 reports whether the leading bytes of a stream look
// like a fragmented MP4 init segment: ftyp followed by a moov that
// carries mvex. This is the gate the CLI uses before attempting the
// native remux — an HLS MPEG-TS track or a WebM track answers false
// and keeps the honest two-file output.
func IsFragmentedMP4(head []byte) bool {
	rs := newSliceSeeker(head)
	_, err := ReadInit(rs)
	return err == nil
}

// Muxable reports whether the file at path starts with a fragmented
// MP4 init segment. A megabyte of head is read: fMP4 init segments have
// empty sample tables and stay far below that, while a progressive
// moov (which answers false by failing to parse) can be arbitrarily
// large — either way the answer is honest.
func Muxable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 1<<20)
	n, _ := io.ReadFull(f, head)
	if n <= 0 {
		return false
	}
	return IsFragmentedMP4(head[:n])
}

// sliceSeeker is a byte slice that satisfies io.ReadSeeker so that the
// same ReadInit code path serves files and in-memory heads.
type sliceSeeker struct {
	data []byte
	off  int64
}

func newSliceSeeker(data []byte) *sliceSeeker { return &sliceSeeker{data: data} }

func (s *sliceSeeker) Read(p []byte) (int, error) {
	if s.off >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n := copy(p, s.data[s.off:])
	s.off += int64(n)
	return n, nil
}

func (s *sliceSeeker) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += s.off
	case io.SeekEnd:
		offset += int64(len(s.data))
	default:
		return 0, fmt.Errorf("bad whence %d", whence)
	}
	if offset < 0 {
		return 0, fmt.Errorf("negative seek")
	}
	s.off = offset
	return s.off, nil
}
