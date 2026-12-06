// Package mp4 reads and writes the ISO base media file format — the box
// tree underneath every MP4 and M4A file. ydl uses it for two jobs:
// deciding whether a downloaded track is a fragmented MP4 (the only shape
// the native remuxer can merge) and rewriting movie fragments while
// merging a video track and an audio track into one playable file.
//
// The parser is deliberately literal. Sizes are read as written, types
// are big-endian uint32 four-character codes, full boxes carry version
// and flags in their first payload word, and anything unexpected is an
// error rather than a guess. A muxer that silently tolerates malformed
// input produces malformed output, and a broken one-file download is
// worse than two honest files.
package mp4

import (
	"encoding/binary"
	"fmt"
)

// headerLen is the standard box header: a 32-bit size and a 4CC type.
// Boxes that need more size room switch to the 16-byte extended header.
const headerLen = 8

// extendedHeaderLen is the large-box header: 32-bit size of 1 followed
// by a 64-bit size.
const extendedHeaderLen = 16

// Box is one parsed box. Payload holds every byte after the header
// (including the 64-bit size when the 32-bit size was 1), so a full box
// starts with version and flags at Payload[0:4]. Offset locates the box
// header inside the buffer it was parsed from, which is what lets
// callers patch fields in place.
type Box struct {
	Type    string
	Payload []byte
	Offset  int64
	Size    int64
}

// Walk calls fn for each top-level box in data, in order. A size of 1
// means a 64-bit size follows the type; a size of 0 means the box runs
// to the end of the buffer. Walking stops at the first error — either
// from fn or from a malformed box — because a box stream with a broken
// size has no recoverable position.
func Walk(data []byte, fn func(b Box) error) error {
	var off int64
	for off < int64(len(data)) {
		b, err := parseBox(data, off)
		if err != nil {
			return err
		}
		if err := fn(b); err != nil {
			return err
		}
		off += b.Size
	}
	return nil
}

// parseBox decodes the box at off without validating its children.
func parseBox(data []byte, off int64) (Box, error) {
	if off+headerLen > int64(len(data)) {
		return Box{}, fmt.Errorf("truncated box header at offset %d", off)
	}
	size := int64(beU32(data[off:]))
	typ := string(data[off+4 : off+8])
	hdr := int64(headerLen)
	if size == 1 {
		if off+extendedHeaderLen > int64(len(data)) {
			return Box{}, fmt.Errorf("truncated extended header at offset %d", off)
		}
		size = int64(beU64(data[off+8:]))
		hdr = extendedHeaderLen
	} else if size == 0 {
		// size 0 means: everything left in this buffer
		size = int64(len(data)) - off
	}
	if size < hdr {
		return Box{}, fmt.Errorf("box %q at offset %d has size %d below its header", typ, off, size)
	}
	if off+size > int64(len(data)) {
		return Box{}, fmt.Errorf("box %q at offset %d overruns its buffer (size %d)", typ, off, size)
	}
	return Box{Type: typ, Payload: data[off+hdr : off+size], Offset: off, Size: size}, nil
}

// Children returns the boxes inside one payload, or an error when the
// payload is not a clean box stream. This is how the muxer descends
// into moov, trak, traf and friends.
func Children(payload []byte) ([]Box, error) {
	var out []Box
	err := Walk(payload, func(b Box) error {
		out = append(out, b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Child returns the first child of the given type inside payload.
func Child(payload []byte, typ string) (Box, bool) {
	boxes, err := Children(payload)
	if err != nil {
		return Box{}, false
	}
	for _, b := range boxes {
		if b.Type == typ {
			return b, true
		}
	}
	return Box{}, false
}

// AppendBox appends a box with the given type and payload to buf and
// returns the extended slice. Sizes above 32 bits would need the
// extended header; nothing ydl writes comes close (movie fragments are
// kilobytes and the merged moov is bounded by the source moovs).
func AppendBox(buf []byte, typ string, payload []byte) []byte {
	n := len(buf)
	buf = append(buf, 0, 0, 0, 0, typ[0], typ[1], typ[2], typ[3])
	buf = append(buf, payload...)
	putBeU32(buf[n:], uint32(headerLen+len(payload)))
	return buf
}

// AppendFullBox appends a full box: version, 24-bit flags, then body.
func AppendFullBox(buf []byte, typ string, version byte, flags uint32, body []byte) []byte {
	head := []byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	return AppendBox(buf, typ, append(head, body...))
}

// RawBox returns the complete bytes of a box (header included) that was
// parsed from data. Patching a field means writing into this slice.
func RawBox(data []byte, b Box) []byte {
	return data[b.Offset : b.Offset+b.Size]
}

// fullbox unpacks version and flags from the first payload word.
// Callers must know the box is actually a full box; the format gives no
// marker to check.
func fullbox(payload []byte) (byte, uint32) {
	return payload[0], beU32(payload[0:4]) & 0x00ffffff
}

func beU32(b []byte) uint32       { return binary.BigEndian.Uint32(b) }
func beU64(b []byte) uint64       { return binary.BigEndian.Uint64(b) }
func putBeU32(b []byte, v uint32) { binary.BigEndian.PutUint32(b, v) }
func putBeU64(b []byte, v uint64) { binary.BigEndian.PutUint64(b, v) }
func appendU32(buf []byte, v uint32) []byte {
	var b [4]byte
	putBeU32(b[:], v)
	return append(buf, b[:]...)
}
func appendU64(buf []byte, v uint64) []byte {
	var b [8]byte
	putBeU64(b[:], v)
	return append(buf, b[:]...)
}
