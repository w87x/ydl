// mux.go: the native fragmented-MP4 remuxer. Given two fMP4 track
// files — one video, one audio — it writes a single valid .mp4: a
// merged moov with two traks, then the fragments of both tracks
// interleaved
// in decode-time order with rewritten movie-fragment headers.
//
// The rewrite rules are narrow and every one of them is enforced
// rather than assumed, because a muxer that almost works is worse than
// no muxer at all:
//
//   - movie-fragment sequence numbers are reissued globally, unique and
//     increasing across BOTH tracks;
//   - every tfhd is normalized to default-base-is-moof with no explicit
//     base-data-offset, so sample data positions live in exactly one
//     coordinate system: relative to the moof that owns them;
//   - every trun must carry a data offset (every real packager writes
//     one); a trun without one is refused, not guessed;
//   - trun data offsets are recomputed from the source anchor (explicit
//     base, moof position, or previous fragment end) through the mdat
//     shift, so samples land byte-accurately inside the relocated mdat;
//   - encrypted fragments (saiz/saio, CENC) are refused — their
//     auxiliary offset tables would need the same rewriting and that
//     is out of scope.
//
// Anything outside these rules keeps the honest two-file output.
package mp4

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"sort"
)

// frag is one movie fragment of one source track, indexed up front so
// the muxer can order fragments across both tracks before writing.
type frag struct {
	moofRaw   []byte // complete moof box bytes, header included
	moofOff   int64  // absolute offset of the moof box in its source file
	mdats     []mdatRef
	srcID     uint32 // track id this fragment talks about in its source
	seq       uint32
	baseTime  uint64 // tfdt decode time, when present
	hasTime   bool
	track     int    // 0 = video source, 1 = audio source
	timescale uint32 // of the owning track, for cross-track ordering
}

// mdatRef locates one mdat payload in a source file. Only the payload
// offset and size matter — the box header is rewritten on output
// because the payload lands at a different position.
type mdatRef struct {
	srcOff int64
	size   int64
}

// trunRef remembers one trun data-offset field that needs patching
// once the new mdat positions are known.
type trunRef struct {
	pos       int   // byte position of the field inside the rewritten moof
	oldAnchor int64 // source-space base the original offset was relative to
	oldOffset int32
}

// Mux merges a fragmented MP4 video track and audio track into outPath.
// Both inputs must be single-track fMP4 files (ReadInit enforces that);
// the output is video trak id 1, audio trak id 2, fragments interleaved
// by decode time. Output is atomic: a .part file is renamed into place
// only after the last byte lands, matching the engine posture.
func Mux(videoPath, audioPath, outPath string) error {
	vf, err := os.Open(videoPath)
	if err != nil {
		return err
	}
	defer vf.Close()
	af, err := os.Open(audioPath)
	if err != nil {
		return err
	}
	defer af.Close()

	vi, err := ReadInit(vf)
	if err != nil {
		return fmt.Errorf("video track: %w", err)
	}
	ai, err := ReadInit(af)
	if err != nil {
		return fmt.Errorf("audio track: %w", err)
	}

	vFrags, err := indexFragments(vf, vi.trackID, 0, vi.timescale)
	if err != nil {
		return fmt.Errorf("video track: %w", err)
	}
	aFrags, err := indexFragments(af, ai.trackID, 1, ai.timescale)
	if err != nil {
		return fmt.Errorf("audio track: %w", err)
	}
	if len(vFrags) == 0 || len(aFrags) == 0 {
		return fmt.Errorf("a track has no movie fragments (video %d, audio %d)", len(vFrags), len(aFrags))
	}

	order := interleave(vFrags, aFrags)
	moovBytes, err := buildMergedMoov(vi, ai)
	if err != nil {
		return err
	}

	partPath := outPath + ".part"
	out, err := os.Create(partPath)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(out, 1<<20)
	defer os.Remove(partPath) // a no-op on success; the rename moves the name away

	written := 0
	write := func(p []byte) error {
		if _, err := w.Write(p); err != nil {
			return err
		}
		written += len(p)
		return nil
	}

	if err := write(AppendBox(nil, "ftyp", vi.ftypPayload)); err != nil {
		return err
	}
	if err := write(moovBytes); err != nil {
		return err
	}

	// prevEnd is the source-space end of the previous fragment data of
	// each track — the anchor truns fall back to when a tfhd names
	// neither an explicit base nor default-base-is-moof
	prevEnd := [2]int64{vi.end, ai.end}
	files := [2]*os.File{vf, af}

	var seq uint32 = 1
	for i := range order {
		f := &order[i]
		moof, refs, err := rewriteMoof(f, prevEnd[f.track], uint32(f.track+1), seq)
		if err != nil {
			return err
		}
		moofStart := int64(written)

		// lay the mdats out behind the rewritten moof, then compute
		// how far each payload moved; trun offsets are patched through
		// that shift so samples land exactly where they lived in the
		// source, modulo the move
		deltas := make([]int64, len(f.mdats))
		pos := moofStart + int64(len(moof))
		for di, m := range f.mdats {
			pos += headerLen // the mdat box header written on output
			deltas[di] = pos - m.srcOff
			pos += m.size
		}
		for _, r := range refs {
			sample := r.oldAnchor + int64(r.oldOffset)
			di := mdatContaining(f.mdats, sample)
			if di < 0 {
				return fmt.Errorf("a trun data offset points at %d, outside its fragment data — refusing to guess", sample)
			}
			putBeU32(moof[r.pos:r.pos+4], uint32(int32(sample+deltas[di]-moofStart)))
		}

		if err := write(moof); err != nil {
			return err
		}
		src := files[f.track]
		for _, m := range f.mdats {
			if err := writeMdatHeader(w, &written, m.size); err != nil {
				return err
			}
			if _, err := src.Seek(m.srcOff, io.SeekStart); err != nil {
				return err
			}
			if _, err := io.CopyN(w, io.LimitReader(src, m.size), m.size); err != nil {
				return fmt.Errorf("copying fragment data: %w", err)
			}
			written += int(m.size)
		}

		if n := len(f.mdats); n > 0 {
			last := f.mdats[n-1]
			prevEnd[f.track] = last.srcOff + last.size
		}
		seq++
	}

	if err := w.Flush(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(partPath, outPath)
}

// writeMdatHeader emits the mdat box header for a payload of the given
// size, switching to the extended 64-bit form when a 32-bit size would
// lie. A whole-file mdat can genuinely exceed 4 GB; moofs never do.
func writeMdatHeader(w *bufio.Writer, written *int, size int64) error {
	total := size + headerLen
	var head []byte
	if total > 0xFFFFFFFF {
		head = make([]byte, extendedHeaderLen)
		putBeU32(head[0:4], 1)
		copy(head[4:8], "mdat")
		putBeU64(head[8:16], uint64(total))
	} else {
		head = make([]byte, headerLen)
		putBeU32(head[0:4], uint32(total))
		copy(head[4:8], "mdat")
	}
	if _, err := w.Write(head); err != nil {
		return err
	}
	*written += len(head)
	return nil
}

// indexFragments walks the rest of a source file after its init
// segment, recording every moof (with its mdats). DASH media segments
// open with styp boxes and may carry emsg and friends between
// fragments; all of those describe the segment stream, not the movie,
// and are skipped.
func indexFragments(f *os.File, srcID uint32, track int, timescale uint32) ([]frag, error) {
	var frags []frag
	var cur *frag
	finish := func() {
		if cur != nil {
			frags = append(frags, *cur)
			cur = nil
		}
	}
	for {
		boxStart, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		typ, size, hdrLen, err := nextBoxHeader(f)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if size == 0 {
			// a box running to end of file: the size is the rest
			st, err := f.Stat()
			if err != nil {
				return nil, err
			}
			size = st.Size() - boxStart
		}
		switch typ {
		case "moof":
			finish()
			raw := make([]byte, size)
			if _, err := f.ReadAt(raw, boxStart); err != nil {
				return nil, fmt.Errorf("reading moof: %w", err)
			}
			cur = &frag{moofRaw: raw, moofOff: boxStart, srcID: srcID, track: track, timescale: timescale}
			if err := cur.parseMeta(); err != nil {
				return nil, err
			}
			if _, err := f.Seek(boxStart+size, io.SeekStart); err != nil {
				return nil, err
			}
		case "mdat":
			if cur == nil {
				return nil, fmt.Errorf("mdat at offset %d before any moof", boxStart)
			}
			cur.mdats = append(cur.mdats, mdatRef{srcOff: boxStart + hdrLen, size: size - hdrLen})
			if _, err := f.Seek(boxStart+size, io.SeekStart); err != nil {
				return nil, err
			}
		default:
			// styp, free, skip, emsg, prft and strangers
			if _, err := f.Seek(boxStart+size, io.SeekStart); err != nil {
				return nil, err
			}
		}
	}
	finish()
	return frags, nil
}

// parseMeta pulls the sequence number and decode time out of a moof.
func (f *frag) parseMeta() error {
	moof, err := parseBox(f.moofRaw, 0)
	if err != nil {
		return err
	}
	boxes, err := Children(moof.Payload)
	if err != nil {
		return fmt.Errorf("parsing moof: %w", err)
	}
	for _, b := range boxes {
		if b.Type != "traf" {
			continue
		}
		trafBoxes, err := Children(b.Payload)
		if err != nil {
			return fmt.Errorf("parsing traf: %w", err)
		}
		for _, t := range trafBoxes {
			switch t.Type {
			case "mfhd":
				if len(t.Payload) >= 8 {
					f.seq = beU32(t.Payload[4:8])
				}
			case "tfdt":
				version, _ := fullbox(t.Payload)
				if version == 1 && len(t.Payload) >= 12 {
					f.baseTime = beU64(t.Payload[4:12])
					f.hasTime = true
				} else if len(t.Payload) >= 8 {
					f.baseTime = uint64(beU32(t.Payload[4:8]))
					f.hasTime = true
				}
			}
		}
	}
	return nil
}

// interleave orders the fragments of both tracks. With tfdt present on
// every fragment — which ffmpeg, gpac and shaka all write — the order
// is true decode time (video first on exact ties). Without tfdt there
// is no honest time axis left, so the fallback interleaves
// proportionally: the track that has emitted the smaller share of its
// fragments goes next. That keeps the file interleaved without
// pretending to know timing the stream never stated.
func interleave(video, audio []frag) []frag {
	all := make([]frag, 0, len(video)+len(audio))
	all = append(all, video...)
	all = append(all, audio...)
	timed := true
	for i := range all {
		if !all[i].hasTime {
			timed = false
			break
		}
	}
	if timed {
		sort.SliceStable(all, func(i, j int) bool {
			ti := float64(all[i].baseTime) / float64(all[i].timescale)
			tj := float64(all[j].baseTime) / float64(all[j].timescale)
			if ti != tj {
				return ti < tj
			}
			return all[i].track < all[j].track
		})
		return all
	}
	out := make([]frag, 0, len(all))
	vi, ai := 0, 0
	for vi < len(video) || ai < len(audio) {
		takeVideo := false
		switch {
		case ai >= len(audio):
			takeVideo = true
		case vi >= len(video):
			takeVideo = false
		default:
			takeVideo = float64(vi)/float64(len(video)) <= float64(ai)/float64(len(audio))
		}
		if takeVideo {
			out = append(out, video[vi])
			vi++
		} else {
			out = append(out, audio[ai])
			ai++
		}
	}
	return out
}

// mdatContaining returns the index of the mdat whose payload holds the
// given absolute source offset, or -1 when none does.
func mdatContaining(mdats []mdatRef, abs int64) int {
	for i, m := range mdats {
		if abs >= m.srcOff && abs < m.srcOff+m.size {
			return i
		}
	}
	return -1
}

// buildMergedMoov writes the two-track movie: the video source mvhd
// (with next_track_ID lifted past both new ids), the video trak, the
// audio trak, and a fresh mvex holding both trex boxes. Track ids are
// renumbered unconditionally — video 1, audio 2 — because two
// single-track files almost always both claim id 1.
func buildMergedMoov(v, a *initSegment) ([]byte, error) {
	vID, err := tkhdTrackIDField(v.trak)
	if err != nil {
		return nil, fmt.Errorf("video moov: %w", err)
	}
	aID, err := tkhdTrackIDField(a.trak)
	if err != nil {
		return nil, fmt.Errorf("audio moov: %w", err)
	}
	putBeU32(vID, 1)
	putBeU32(aID, 2)

	if err := patchMvhdNextTrackID(v.mvhd, 3); err != nil {
		return nil, fmt.Errorf("video moov: %w", err)
	}
	putBeU32(v.trex.Payload[4:8], 1)
	putBeU32(a.trex.Payload[4:8], 2)

	var payload []byte
	payload = append(payload, RawBox(v.moovPayload, v.mvhd)...)
	payload = append(payload, RawBox(v.moovPayload, v.trak)...)
	payload = append(payload, RawBox(a.moovPayload, a.trak)...)
	var mvex []byte
	mvex = append(mvex, RawBox(v.moovPayload, v.trex)...)
	mvex = append(mvex, RawBox(a.moovPayload, a.trex)...)
	payload = AppendBox(payload, "mvex", mvex)
	return AppendBox(nil, "moov", payload), nil
}

// patchMvhdNextTrackID sets the next track id in an mvhd. The field
// lives after the fixed rate/volume/matrix/predefined tail, whose
// position depends only on the version. mehd boxes are dropped rather
// than merged: fragment durations are optional hints and the two
// sources would disagree on the movie timescale anyway.
func patchMvhdNextTrackID(mvhd Box, id uint32) error {
	version, _ := fullbox(mvhd.Payload)
	off := 96 // version 0: 4 ver/flags + 16 time fields + 76 tail
	if version == 1 {
		off = 108 // 64-bit time fields push the tail 12 bytes later
	}
	if off+4 > len(mvhd.Payload) {
		return fmt.Errorf("mvhd is too short for next_track_ID")
	}
	putBeU32(mvhd.Payload[off:off+4], id)
	return nil
}

// rewriteMoof rebuilds one moof for its new home: a fresh sequence
// number, the remapped track id, and tfhd boxes normalized to
// default-base-is-moof. Trun data offsets are zeroed here and patched
// by the caller once the new mdat positions are known; their positions
// are returned in refs.
func rewriteMoof(f *frag, prevEnd int64, trackID, seq uint32) ([]byte, []trunRef, error) {
	moof, err := parseBox(f.moofRaw, 0)
	if err != nil {
		return nil, nil, err
	}
	boxes, err := Children(moof.Payload)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing moof: %w", err)
	}
	var body []byte
	var refs []trunRef
	for _, c := range boxes {
		switch c.Type {
		case "mfhd":
			p := append([]byte(nil), c.Payload...)
			if len(p) < 8 {
				return nil, nil, fmt.Errorf("mfhd is too short for a sequence number")
			}
			putBeU32(p[4:8], seq)
			body = AppendBox(body, "mfhd", p)
		case "traf":
			body, err = rewriteTraf(body, f, c, trackID, prevEnd, &refs)
			if err != nil {
				return nil, nil, err
			}
		default:
			body = append(body, RawBox(moof.Payload, c)...)
		}
	}
	out := AppendBox(nil, "moof", body)
	// field positions were recorded in moof-payload space; the moof
	// box header sits in front of them
	for i := range refs {
		refs[i].pos += headerLen
	}
	return out, refs, nil
}

// rewriteTraf rebuilds one traf into the moof body under construction.
// trafStart is where the traf box will sit inside that body, which is
// what makes trun field positions computable before the bytes exist.
func rewriteTraf(moofBody []byte, f *frag, traf Box, trackID uint32, prevEnd int64, refs *[]trunRef) ([]byte, error) {
	trafBoxes, err := Children(traf.Payload)
	if err != nil {
		return nil, fmt.Errorf("parsing traf: %w", err)
	}
	tfhd, ok := childOf(trafBoxes, "tfhd")
	if !ok {
		return nil, fmt.Errorf("traf has no tfhd")
	}
	_, tfhdFlags := fullbox(tfhd.Payload)
	if len(tfhd.Payload) < 8 {
		return nil, fmt.Errorf("tfhd is too short for a track id")
	}
	if got := beU32(tfhd.Payload[4:8]); got != f.srcID {
		return nil, fmt.Errorf("traf references track id %d in a single-track file that claims id %d — refusing to guess", got, f.srcID)
	}

	// the anchor the trun offsets were relative to in the source
	var anchor int64
	switch {
	case tfhdFlags&0x000001 != 0: // base-data-offset-present wins
		if len(tfhd.Payload) < 16 {
			return nil, fmt.Errorf("tfhd is too short for base_data_offset")
		}
		anchor = int64(beU64(tfhd.Payload[8:16]))
	case tfhdFlags&0x020000 != 0: // default-base-is-moof
		anchor = f.moofOff
	default:
		// end of the previous fragment data in this track; the init
		// end stands in for the first fragment
		anchor = prevEnd
	}

	trafStart := len(moofBody)
	var trafBody []byte
	for _, c := range trafBoxes {
		switch c.Type {
		case "tfhd":
			nb, err := rewriteTFHD(trafBody, tfhd, trackID)
			if err != nil {
				return nil, err
			}
			trafBody = nb
		case "trun":
			_, trunFlags := fullbox(c.Payload)
			if trunFlags&0x000001 == 0 {
				return nil, fmt.Errorf("a trun carries no data offset — this remuxer only merges streams where every trun states where its samples live")
			}
			if len(c.Payload) < 12 {
				return nil, fmt.Errorf("trun is too short for a data offset")
			}
			// data_offset sits after ver/flags and sample_count, both
			// 32-bit in either trun version
			fieldPos := trafStart + headerLen + len(trafBody) + headerLen + 4 + 4
			*refs = append(*refs, trunRef{
				pos:       fieldPos,
				oldAnchor: anchor,
				oldOffset: int32(beU32(c.Payload[8:12])),
			})
			trafBody = append(trafBody, RawBox(traf.Payload, c)...)
		case "saiz", "saio":
			return nil, fmt.Errorf("encrypted (CENC) fragments carry auxiliary offset tables the remuxer does not rewrite")
		default:
			// tfdt and anything exotic ride along unchanged
			trafBody = append(trafBody, RawBox(traf.Payload, c)...)
		}
	}
	return append(moofBody, AppendBox(nil, "traf", trafBody)...), nil
}

// rewriteTFHD rebuilds a tfhd for the new track id with
// default-base-is-moof set and base_data_offset dropped. The other
// optional defaults (sample description index, durations, sizes,
// flags) are carried over verbatim, because the samples they describe
// did not change.
func rewriteTFHD(buf []byte, tfhd Box, trackID uint32) ([]byte, error) {
	version, flags := fullbox(tfhd.Payload)
	p := tfhd.Payload
	q := 8 // past ver/flags and track_ID
	if flags&0x000001 != 0 {
		q += 8 // past base_data_offset, which is being dropped
	}
	var body []byte
	body = appendU32(body, trackID)
	carry := func(present bool) (uint32, bool) {
		if !present {
			return 0, true
		}
		if q+4 > len(p) {
			return 0, false
		}
		v := beU32(p[q : q+4])
		q += 4
		return v, true
	}
	for _, bit := range []uint32{0x000002, 0x000008, 0x000010, 0x000020} {
		v, ok := carry(flags&bit != 0)
		if !ok {
			return nil, fmt.Errorf("tfhd optional fields overrun the box")
		}
		if flags&bit != 0 {
			body = appendU32(body, v)
		}
	}
	return AppendFullBox(buf, "tfhd", version, (flags&^0x000001)|0x020000, body), nil
}

// childOf finds the first box of a type among already-parsed children.
func childOf(boxes []Box, typ string) (Box, bool) {
	for _, b := range boxes {
		if b.Type == typ {
			return b, true
		}
	}
	return Box{}, false
}
