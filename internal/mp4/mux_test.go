package mp4

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The muxer tests build two tiny fragmented MP4 streams by hand — init
// plus a few fragments of unique dummy sample bytes — run the muxer,
// and then walk the output the way a demuxer would: box sequence,
// sequence numbers, track ids, and the exact byte each trun data
// offset points at. A muxer is only trustworthy if the bytes land
// where the rewritten offsets say they land, so the tests verify the
// sample bytes themselves, not just the structure.

type trackSpec struct {
	timescale uint32
	handler   string // hdlr: vide or soun
	stsdType  string // sample entry: avc1 or mp4a
	trackID   uint32
}

// buildInit writes ftyp + moov for one track. The stbl is a shell —
// sample tables are empty in fragmented MP4 — but the stsd carries the
// real sample entry, which the merged moov must preserve.
func buildInit(spec trackSpec) []byte {
	var out []byte
	out = AppendBox(out, "ftyp", []byte("isom\x00\x00\x02\x00isomiso2avc1mp41"))

	mvhd := make([]byte, 100)              // v0 mvhd, tail left zero
	putBeU32(mvhd[12:16], 1000)            // timescale
	putBeU32(mvhd[96:100], spec.trackID+1) // next_track_ID

	tkhd := make([]byte, 84)
	putBeU32(tkhd[4:8], 7) // flags: enabled, in movie, in preview
	putBeU32(tkhd[12:16], spec.trackID)

	mdhd := make([]byte, 24)
	mdhd[0] = 0 // version 0
	putBeU32(mdhd[12:16], spec.timescale)

	hdlr := make([]byte, 24)
	copy(hdlr[8:12], spec.handler)

	// stsd is a fullbox: version/flags, one entry count, then the
	// sample entries. The codec name rides in the entry box type,
	// which the merged moov must preserve.
	stsd := AppendFullBox(nil, "stsd", 0, 0, func() []byte {
		body := appendU32(nil, 1)
		entry := make([]byte, 8) // 6 reserved + 2 data_ref_index
		return append(body, AppendBox(nil, spec.stsdType, entry)...)
	}())
	stbl := AppendBox(nil, "stbl", stsd)
	minf := AppendBox(nil, "minf", stbl)

	var mdiaBody []byte
	mdiaBody = AppendBox(mdiaBody, "mdhd", mdhd)
	mdiaBody = AppendBox(mdiaBody, "hdlr", hdlr)
	mdiaBody = AppendBox(mdiaBody, "minf", minf)
	mdia := AppendBox(nil, "mdia", mdiaBody)

	var trakBody []byte
	trakBody = AppendBox(trakBody, "tkhd", tkhd)
	trakBody = append(trakBody, mdia...) // mdia is already a complete box

	// trex: track_ID then the defaults fragments inherit
	trex := make([]byte, 24)
	putBeU32(trex[4:8], spec.trackID)

	var moovBody []byte
	moovBody = AppendBox(moovBody, "mvhd", mvhd)
	moovBody = AppendBox(moovBody, "trak", trakBody)
	moovBody = AppendBox(moovBody, "mvex", AppendBox(nil, "trex", trex))

	out = AppendBox(out, "moov", moovBody)
	return out
}

type fragSpec struct {
	seq      uint32
	baseTime uint64 // tfdt, in track timescale units
	data     []byte // the whole mdat payload
	samples  int    // how many trun samples carve the payload into
}

// buildFragment writes one moof + mdat pair. With explicitBase the
// tfhd carries an absolute base_data_offset (patched by the caller once
// the stream layout is known); otherwise default-base-is-moof is used
// and the data offset is computed against the moof position directly.
func buildFragment(spec trackSpec, fs fragSpec, explicitBase bool) (moof, mdat []byte) {
	tfhdFlags := uint32(0x020000) // default-base-is-moof
	if explicitBase {
		tfhdFlags = 0x000001 // base-data-offset-present
	}
	tfhd := AppendFullBox(nil, "tfhd", 0, tfhdFlags, func() []byte {
		b := appendU32(nil, spec.trackID)
		if explicitBase {
			b = appendU64(b, 0) // patched later with the real position
		}
		return b
	}())

	tfdt := AppendFullBox(nil, "tfdt", 1, 0, func() []byte {
		return appendU64(nil, fs.baseTime)
	}())

	// trun: data offset + per-sample duration, size and flags. The
	// placeholder offset is patched once the moof length is known.
	trunFlags := uint32(0x000701)
	sampleSize := len(fs.data) / fs.samples
	var trunBody []byte
	trunBody = appendU32(trunBody, uint32(fs.samples))
	trunBody = appendU32(trunBody, 0) // data_offset placeholder
	for i := 0; i < fs.samples; i++ {
		trunBody = appendU32(trunBody, 1024) // duration
		trunBody = appendU32(trunBody, uint32(sampleSize))
		trunBody = appendU32(trunBody, 0x02000000) // sync sample
	}
	trun := AppendFullBox(nil, "trun", 0, trunFlags, trunBody)

	mfhd := AppendFullBox(nil, "mfhd", 0, 0, appendU32(nil, fs.seq))

	var trafBody []byte
	trafBody = append(trafBody, tfhd...)
	trafBody = append(trafBody, tfdt...)
	trafBody = append(trafBody, trun...)

	var moofBody []byte
	moofBody = append(moofBody, mfhd...)
	moofBody = append(moofBody, AppendBox(nil, "traf", trafBody)...)
	moof = AppendBox(nil, "moof", moofBody)

	// patch the trun data offset: with default-base-is-moof the base is
	// the moof start, and the mdat payload follows the moof plus its
	// own 8-byte header
	if !explicitBase {
		patchTrunDataOffset(moof, int32(len(moof)+headerLen))
	}
	mdat = AppendBox(nil, "mdat", fs.data)
	return moof, mdat
}

// patchTrunDataOffset rewrites the data offset of the first trun in a
// moof. The tests use it to finish fragments whose layout depends on
// their own encoded size.
func patchTrunDataOffset(moof []byte, offset int32) {
	m, err := parseBox(moof, 0)
	if err != nil {
		panic(err)
	}
	boxes, err := Children(m.Payload)
	if err != nil {
		panic(err)
	}
	for _, b := range boxes {
		if b.Type != "traf" {
			continue
		}
		trafBoxes, err := Children(b.Payload)
		if err != nil {
			panic(err)
		}
		for _, t := range trafBoxes {
			if t.Type == "trun" {
				putBeU32(t.Payload[8:12], uint32(offset))
				return
			}
		}
	}
	panic("no trun to patch")
}

// patchTFHDBase sets the absolute base_data_offset of the first tfhd
// in a moof, for streams exercising the explicit-base path.
func patchTFHDBase(moof []byte, base int64) {
	m, err := parseBox(moof, 0)
	if err != nil {
		panic(err)
	}
	boxes, err := Children(m.Payload)
	if err != nil {
		panic(err)
	}
	for _, b := range boxes {
		if b.Type != "traf" {
			continue
		}
		trafBoxes, _ := Children(b.Payload)
		for _, t := range trafBoxes {
			if t.Type == "tfhd" {
				putBeU64(t.Payload[8:16], uint64(base))
				return
			}
		}
	}
	panic("no tfhd to patch")
}

// buildStream assembles a complete fragmented track file.
func buildStream(spec trackSpec, frags []fragSpec, explicitBase bool) []byte {
	out := buildInit(spec)
	for _, fs := range frags {
		moof, mdat := buildFragment(spec, fs, explicitBase)
		if explicitBase {
			// the base is the absolute mdat payload position in the
			// finished stream, which is knowable right here
			patchTFHDBase(moof, int64(len(out)+len(moof)+headerLen))
		}
		out = append(out, moof...)
		out = append(out, mdat...)
	}
	return out
}

func videoSpec() trackSpec {
	return trackSpec{timescale: 90000, handler: "vide", stsdType: "avc1", trackID: 1}
}

func audioSpec() trackSpec {
	return trackSpec{timescale: 48000, handler: "soun", stsdType: "mp4a", trackID: 1}
}

func sampleBytes(prefix string, i int) []byte {
	return []byte(fmt.Sprintf("%s-sample-%d!!", prefix, i))
}

// videoFrags and audioFrags interleave on the decode-time axis:
// video fragments land at 0s, 1s, 2s and audio at 0.5s, 1.5s, 2.5s.
func videoFrags() []fragSpec {
	return []fragSpec{
		{seq: 1, baseTime: 0, data: sampleBytes("video", 1), samples: 2},
		{seq: 2, baseTime: 90000, data: sampleBytes("video", 2), samples: 2},
		{seq: 3, baseTime: 180000, data: sampleBytes("video", 3), samples: 2},
	}
}

func audioFrags() []fragSpec {
	return []fragSpec{
		{seq: 1, baseTime: 24000, data: sampleBytes("audio", 1), samples: 2},
		{seq: 2, baseTime: 72000, data: sampleBytes("audio", 2), samples: 2},
		{seq: 3, baseTime: 120000, data: sampleBytes("audio", 3), samples: 2},
	}
}

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func muxPair(t *testing.T, explicitBase bool) []byte {
	t.Helper()
	video := buildStream(videoSpec(), videoFrags(), explicitBase)
	audio := buildStream(audioSpec(), audioFrags(), explicitBase)
	vp := writeTemp(t, "video.mp4", video)
	ap := writeTemp(t, "audio.m4a", audio)
	out := filepath.Join(t.TempDir(), "merged.mp4")
	if err := Mux(vp, ap, out); err != nil {
		t.Fatalf("Mux failed: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out + ".part"); !os.IsNotExist(err) {
		t.Fatal("the .part file must be renamed away on success")
	}
	return data
}

// verify walks a muxed file like a demuxer: it reconstructs where each
// trun says its samples live and checks those bytes against the
// expected payloads. wantTrackOrder lists the tfhd track id of each
// moof in output order; wantFirstSample lists the bytes the first
// sample of each moof must start with.
func verify(t *testing.T, data []byte, wantTrackOrder []uint32, wantFirstSample [][]byte) {
	t.Helper()

	var moofs []Box
	var topTypes []string
	if err := Walk(data, func(b Box) error {
		topTypes = append(topTypes, b.Type)
		if b.Type == "moof" {
			moofs = append(moofs, b)
		}
		return nil
	}); err != nil {
		t.Fatalf("output is not a clean box stream: %v", err)
	}
	if topTypes[0] != "ftyp" || topTypes[1] != "moov" {
		t.Fatalf("output must open with ftyp + moov, got %v", topTypes[:2])
	}
	if len(moofs) != len(wantTrackOrder) {
		t.Fatalf("want %d moofs, got %d", len(wantTrackOrder), len(moofs))
	}

	// the merged moov: two traks, video first, ids 1 and 2, both trex
	// boxes present, sample entries preserved
	var moovTop []Box
	if err := Walk(data, func(b Box) error {
		if b.Type == "moov" {
			moovTop = append(moovTop, b)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	moovChildren, err := Children(moovTop[0].Payload)
	if err != nil {
		t.Fatal(err)
	}
	var trakCount, trexCount int
	var tkhdIDs, trexIDs []uint32
	for _, c := range moovChildren {
		switch c.Type {
		case "trak":
			trakCount++
			if id, err := trackIDOfTkhd(c); err == nil {
				tkhdIDs = append(tkhdIDs, id)
			}
			stsdChild, ok := Child(c.Payload, "mdia")
			if ok {
				if s, ok := Child(stsdChild.Payload, "minf"); ok {
					if d, ok := Child(s.Payload, "stbl"); ok {
						if e, ok := Child(d.Payload, "stsd"); ok {
							// stsd is a fullbox: version/flags then entry count
							entries, _ := Children(e.Payload[8:])
							if len(entries) > 0 {
								if trakCount == 1 && entries[0].Type != "avc1" {
									t.Fatalf("video trak must keep avc1, got %s", entries[0].Type)
								}
								if trakCount == 2 && entries[0].Type != "mp4a" {
									t.Fatalf("audio trak must keep mp4a, got %s", entries[0].Type)
								}
							}
						}
					}
				}
			}
		case "mvex":
			ex, _ := Children(c.Payload)
			for _, e := range ex {
				if e.Type == "trex" {
					trexCount++
					trexIDs = append(trexIDs, beU32(e.Payload[4:8]))
				}
			}
		}
	}
	if trakCount != 2 || trexCount != 2 {
		t.Fatalf("merged moov must carry 2 traks and 2 trex boxes, got %d/%d", trakCount, trexCount)
	}
	if tkhdIDs[0] != 1 || tkhdIDs[1] != 2 {
		t.Fatalf("trak ids must be video 1 then audio 2, got %v", tkhdIDs)
	}
	if trexIDs[0] != 1 || trexIDs[1] != 2 {
		t.Fatalf("trex ids must be 1 then 2, got %v", trexIDs)
	}

	// fragments: sequence numbers unique and increasing, track order
	// as expected, every trun data offset landing inside the mdat
	// that follows its moof, pointing at the expected sample bytes
	var lastSeq uint32
	for mi, moof := range moofs {
		moofStart := moof.Offset
		moofBoxes, err := Children(moof.Payload)
		if err != nil {
			t.Fatalf("moof %d: %v", mi, err)
		}
		var seq uint32
		var trackID uint32
		var dataOffset int32
		var sawTrun bool
		for _, b := range moofBoxes {
			switch b.Type {
			case "mfhd":
				seq = beU32(b.Payload[4:8])
			case "traf":
				trafBoxes, _ := Children(b.Payload)
				for _, tb := range trafBoxes {
					switch tb.Type {
					case "tfhd":
						_, flags := fullbox(tb.Payload)
						trackID = beU32(tb.Payload[4:8])
						if flags&0x000001 != 0 {
							t.Fatalf("moof %d: tfhd must not carry base_data_offset after normalization", mi)
						}
						if flags&0x020000 == 0 {
							t.Fatalf("moof %d: tfhd must set default-base-is-moof", mi)
						}
					case "trun":
						if !sawTrun {
							dataOffset = int32(beU32(tb.Payload[8:12]))
							sawTrun = true
						}
					}
				}
			}
		}
		if mi > 0 && seq <= lastSeq {
			t.Fatalf("sequence numbers must be unique and increasing: %d after %d", seq, lastSeq)
		}
		lastSeq = seq
		if trackID != wantTrackOrder[mi] {
			t.Fatalf("moof %d: track id %d, want %d (interleaving order is wrong)", mi, trackID, wantTrackOrder[mi])
		}
		if !sawTrun {
			t.Fatalf("moof %d has no trun", mi)
		}

		// the mdats owned by this moof: every mdat until the next moof.
		// Offsets from the tail walk are relative to the tail, so the
		// moof end is added back before comparing with absolute sample
		// positions.
		moofEnd := moof.Offset + moof.Size
		var mdats []Box
		if err := Walk(data[moofEnd:], func(b Box) error {
			if b.Type == "moof" {
				return fmt.Errorf("stop")
			}
			if b.Type == "mdat" {
				mdats = append(mdats, b)
			}
			return nil
		}); err != nil && err.Error() != "stop" {
			t.Fatalf("moof %d tail is not a clean box stream: %v", mi, err)
		}
		if len(mdats) == 0 {
			t.Fatalf("moof %d owns no mdat", mi)
		}

		abs := moofStart + int64(dataOffset)
		var hit *Box
		for i := range mdats {
			m := &mdats[i]
			payloadStart := moofEnd + m.Offset + headerLen
			payloadEnd := moofEnd + m.Offset + m.Size
			if abs >= payloadStart && abs < payloadEnd {
				hit = m
				m.Offset += moofEnd // make the box absolute for the check below
			}
		}
		if hit == nil {
			t.Fatalf("moof %d: trun data offset points at %d, outside its mdats", mi, abs)
		}
		payload := data[hit.Offset+headerLen : hit.Offset+hit.Size]
		at := abs - (hit.Offset + headerLen)
		if want := wantFirstSample[mi]; want != nil {
			if !bytes.HasPrefix(payload[at:], want) {
				t.Fatalf("moof %d: sample bytes at the recomputed offset are %q, want prefix %q",
					mi, payload[at:at+16], want)
			}
		}
	}
}

func TestMuxInterleavesInDecodeTimeOrder(t *testing.T) {
	data := muxPair(t, false)

	// video at 0s, audio at 0.5s, video at 1s, audio at 1.5s, video at
	// 2s, audio at 2.5s: the whole point of decode-time interleaving
	verify(t, data,
		[]uint32{1, 2, 1, 2, 1, 2},
		[][]byte{
			sampleBytes("video", 1), sampleBytes("audio", 1),
			sampleBytes("video", 2), sampleBytes("audio", 2),
			sampleBytes("video", 3), sampleBytes("audio", 3),
		})

	// every source sample byte must survive the merge somewhere
	for _, prefix := range []string{"video", "audio"} {
		for i := 1; i <= 3; i++ {
			if !strings.Contains(string(data), fmt.Sprintf("%s-sample-%d", prefix, i)) {
				t.Errorf("sample data %s-%d lost in the merge", prefix, i)
			}
		}
	}
}

func TestMuxExplicitBaseDataOffset(t *testing.T) {
	// streams that carry absolute base_data_offset in every tfhd —
	// the anchor style ffmpeg writes — must come out just as correct
	data := muxPair(t, true)
	verify(t, data,
		[]uint32{1, 2, 1, 2, 1, 2},
		[][]byte{
			sampleBytes("video", 1), sampleBytes("audio", 1),
			sampleBytes("video", 2), sampleBytes("audio", 2),
			sampleBytes("video", 3), sampleBytes("audio", 3),
		})
}

func TestMuxWithoutTfdtFallsBackToProportional(t *testing.T) {
	// streams without tfdt have no time axis; the muxer interleaves
	// proportionally, which for equal fragment counts alternates
	specs := []fragSpec{}
	for i := 1; i <= 3; i++ {
		specs = append(specs, fragSpec{seq: uint32(i), data: sampleBytes("video", i), samples: 1})
	}
	aspecs := []fragSpec{}
	for i := 1; i <= 3; i++ {
		aspecs = append(aspecs, fragSpec{seq: uint32(i), data: sampleBytes("audio", i), samples: 1})
	}
	video := buildStream(videoSpec(), specs, false)
	audio := buildStream(audioSpec(), aspecs, false)

	// strip the tfdt boxes: no decode times anywhere
	video = removeBoxes(video, "tfdt")
	audio = removeBoxes(audio, "tfdt")

	vp := writeTemp(t, "v.mp4", video)
	ap := writeTemp(t, "a.m4a", audio)
	out := filepath.Join(t.TempDir(), "merged.mp4")
	if err := Mux(vp, ap, out); err != nil {
		t.Fatalf("Mux failed: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	// 3 video + 3 audio with proportional interleave alternates
	verify(t, data,
		[]uint32{1, 2, 1, 2, 1, 2},
		[][]byte{
			sampleBytes("video", 1), sampleBytes("audio", 1),
			sampleBytes("video", 2), sampleBytes("audio", 2),
			sampleBytes("video", 3), sampleBytes("audio", 3),
		})
}

// removeBoxes rebuilds a stream without boxes of the given type at any
// moof depth, keeping every other byte identical.
func removeBoxes(stream []byte, typ string) []byte {
	var out []byte
	var off int64
	for off < int64(len(stream)) {
		b, err := parseBox(stream, off)
		if err != nil {
			panic(err)
		}
		raw := stream[b.Offset : b.Offset+b.Size]
		if b.Type == "moof" {
			raw = removeFromMoof(raw, typ)
		}
		out = append(out, raw...)
		off += b.Size
	}
	return out
}

func removeFromMoof(moof []byte, typ string) []byte {
	m, err := parseBox(moof, 0)
	if err != nil {
		panic(err)
	}
	boxes, err := Children(m.Payload)
	if err != nil {
		panic(err)
	}
	var body []byte
	for _, b := range boxes {
		if b.Type == "traf" {
			trafBoxes, _ := Children(b.Payload)
			var trafBody []byte
			for _, tb := range trafBoxes {
				if tb.Type != typ {
					trafBody = append(trafBody, RawBox(b.Payload, tb)...)
				}
			}
			body = append(body, AppendBox(nil, "traf", trafBody)...)
			continue
		}
		if b.Type != typ {
			body = append(body, RawBox(m.Payload, b)...)
		}
	}
	out := AppendBox(nil, "moof", body)
	// the trun data offsets were relative to the old moof length; the
	// rebuilt moof is shorter, so they must move with it
	patchTrunDataOffset(out, int32(len(out)+headerLen))
	return out
}

func TestMuxRefusesNonFragmentedInput(t *testing.T) {
	video := buildStream(videoSpec(), videoFrags(), false)
	// a progressive mp4: ftyp + moov without mvex
	var prog []byte
	prog = AppendBox(prog, "ftyp", []byte("isom"))
	var moovBody []byte
	moovBody = AppendBox(moovBody, "mvhd", make([]byte, 100))
	moovBody = AppendBox(moovBody, "trak", []byte("full sample tables live here"))
	prog = AppendBox(prog, "moov", moovBody)

	vp := writeTemp(t, "v.mp4", video)
	ap := writeTemp(t, "a.mp4", prog)
	out := filepath.Join(t.TempDir(), "merged.mp4")
	err := Mux(vp, ap, out)
	if err == nil {
		t.Fatal("progressive MP4 input must be refused")
	}
	if !strings.Contains(err.Error(), "audio track") {
		t.Fatalf("refusal must name the offending track: %v", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatal("a refused mux must not leave output behind")
	}

	// MPEG-TS input: not even boxes
	ts := writeTemp(t, "a.ts", []byte{0x47, 0x40, 0x00, 0x10, 0x00, 0x00, 0xb0, 0x0d})
	if err := Mux(vp, ts, out); err == nil {
		t.Fatal("MPEG-TS input must be refused")
	}
}

func TestMuxRefusesEncryptedFragments(t *testing.T) {
	video := buildStream(videoSpec(), videoFrags(), false)
	audio := buildStream(audioSpec(), audioFrags(), false)
	// graft a saio box into the first audio fragment
	audio = graftBox(audio, "saio", AppendFullBox(nil, "saio", 0, 0, nil))

	vp := writeTemp(t, "v.mp4", video)
	ap := writeTemp(t, "a.m4a", audio)
	out := filepath.Join(t.TempDir(), "merged.mp4")
	err := Mux(vp, ap, out)
	if err == nil {
		t.Fatal("CENC fragments must be refused")
	}
	if !strings.Contains(err.Error(), "encrypted") {
		t.Fatalf("refusal must name the encryption limitation: %v", err)
	}
}

func TestMuxRefusesTrunWithoutDataOffset(t *testing.T) {
	video := buildStream(videoSpec(), videoFrags(), false)
	audio := buildStream(audioSpec(), audioFrags(), false)
	// flip the first audio trun to carry no data offset
	audio = mangleFirstTrunFlags(audio)

	vp := writeTemp(t, "v.mp4", video)
	ap := writeTemp(t, "a.m4a", audio)
	out := filepath.Join(t.TempDir(), "merged.mp4")
	err := Mux(vp, ap, out)
	if err == nil {
		t.Fatal("a trun without a data offset must be refused")
	}
	if !strings.Contains(err.Error(), "data offset") {
		t.Fatalf("refusal must name the missing data offset: %v", err)
	}
}

// graftBox inserts a raw box into the traf of the first moof of a
// stream, after the tfhd.
func graftBox(stream []byte, typ string, raw []byte) []byte {
	var out []byte
	var off int64
	grafted := false
	for off < int64(len(stream)) {
		b, err := parseBox(stream, off)
		if err != nil {
			panic(err)
		}
		rawBoxBytes := stream[b.Offset : b.Offset+b.Size]
		if b.Type == "moof" && !grafted {
			m, _ := parseBox(rawBoxBytes, 0)
			boxes, _ := Children(m.Payload)
			var body []byte
			for _, c := range boxes {
				if c.Type == "traf" {
					trafBoxes, _ := Children(c.Payload)
					var trafBody []byte
					for i, tb := range trafBoxes {
						trafBody = append(trafBody, RawBox(c.Payload, tb)...)
						if i == 0 {
							trafBody = append(trafBody, raw...)
						}
					}
					body = append(body, AppendBox(nil, "traf", trafBody)...)
					grafted = true
					continue
				}
				body = append(body, RawBox(m.Payload, c)...)
			}
			rawBoxBytes = AppendBox(nil, "moof", body)
		}
		out = append(out, rawBoxBytes...)
		off += b.Size
	}
	return out
}

// mangleFirstTrunFlags clears the data-offset-present bit of the first
// trun in the first moof of a stream.
func mangleFirstTrunFlags(stream []byte) []byte {
	clearOffsetBit := func(trun Box) {
		_, flags := fullbox(trun.Payload)
		flags &^= 0x000001
		trun.Payload[1] = byte(flags >> 16)
		trun.Payload[2] = byte(flags >> 8)
		trun.Payload[3] = byte(flags)
	}
	var out []byte
	var off int64
	mangled := false
	for off < int64(len(stream)) {
		b, err := parseBox(stream, off)
		if err != nil {
			panic(err)
		}
		rawBoxBytes := append([]byte(nil), stream[b.Offset:b.Offset+b.Size]...)
		if b.Type == "moof" && !mangled {
			m, _ := parseBox(rawBoxBytes, 0)
			boxes, _ := Children(m.Payload)
			var body []byte
			for _, c := range boxes {
				if c.Type == "traf" {
					trafBoxes, _ := Children(c.Payload)
					var trafBody []byte
					for _, tb := range trafBoxes {
						if tb.Type == "trun" && !mangled {
							clearOffsetBit(tb)
							mangled = true
						}
						trafBody = append(trafBody, RawBox(c.Payload, tb)...)
					}
					body = append(body, AppendBox(nil, "traf", trafBody)...)
					continue
				}
				body = append(body, RawBox(m.Payload, c)...)
			}
			rawBoxBytes = AppendBox(nil, "moof", body)
		}
		out = append(out, rawBoxBytes...)
		off += b.Size
	}
	return out
}
