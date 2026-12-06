package mp4

import (
	"bytes"
	"strings"
	"testing"
)

// The reader/writer pair is the foundation under the remuxer, so it is
// tested first and hardest: every layout the format allows — 32-bit
// sizes, 64-bit extended sizes, size 0 running to end of buffer — must
// round-trip exactly, because the muxer relocates bytes by trusting
// these numbers.

func box(t *testing.T, typ string, payload []byte) []byte {
	t.Helper()
	return AppendBox(nil, typ, payload)
}

func TestAppendBoxRoundTrip(t *testing.T) {
	raw := AppendBox(nil, "free", []byte{1, 2, 3})
	if len(raw) != headerLen+3 {
		t.Fatalf("box is %d bytes, want %d", len(raw), headerLen+3)
	}
	if raw[4] != 'f' || raw[5] != 'r' || raw[6] != 'e' || raw[7] != 'e' {
		t.Fatalf("type bytes wrong: % x", raw[4:8])
	}
	if beU32(raw[0:4]) != 11 {
		t.Fatalf("size field is %d, want 11", beU32(raw[0:4]))
	}

	var buf []byte
	buf = AppendBox(buf, "ftyp", []byte("payload"))
	buf = AppendBox(buf, "moov", []byte("movie"))
	var types []string
	if err := Walk(buf, func(b Box) error {
		types = append(types, b.Type)
		if !bytes.Equal(b.Payload, []byte("payload")) && b.Type == "ftyp" {
			t.Errorf("ftyp payload mangled: %q", b.Payload)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(types) != 2 || types[0] != "ftyp" || types[1] != "moov" {
		t.Fatalf("walk order wrong: %v", types)
	}
}

func TestAppendFullBox(t *testing.T) {
	raw := AppendFullBox(nil, "mfhd", 0, 0x020000, []byte{9, 0, 0, 1})
	b, err := parseBox(raw, 0)
	if err != nil {
		t.Fatal(err)
	}
	version, flags := fullbox(b.Payload)
	if version != 0 {
		t.Fatalf("version byte is %d", version)
	}
	// flags are 24-bit; 0x020000 must survive the split write
	if flags != 0x020000 {
		t.Fatalf("flags are %#x, want 0x020000", flags)
	}
	if !bytes.Equal(b.Payload[4:], []byte{9, 0, 0, 1}) {
		t.Fatalf("body mangled: % x", b.Payload[4:])
	}
}

func TestWalkExtendedSize(t *testing.T) {
	// size 1 in the 32-bit field switches to a 64-bit size
	var raw []byte
	raw = append(raw, 0, 0, 0, 1)
	raw = append(raw, "skip"...)
	var size [8]byte
	putBeU64(size[:], 24)
	raw = append(raw, size[:]...)
	raw = append(raw, make([]byte, 8)...)

	var sizes []int64
	if err := Walk(raw, func(b Box) error {
		sizes = append(sizes, b.Size)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 1 || sizes[0] != 24 {
		t.Fatalf("extended sizes wrong: %v", sizes)
	}
}

func TestWalkSizeZeroRunsToEnd(t *testing.T) {
	var raw []byte
	raw = append(raw, 0, 0, 0, 0)
	raw = append(raw, "mdat"...)
	raw = append(raw, []byte("tail")...)

	var sizes []int64
	if err := Walk(raw, func(b Box) error {
		sizes = append(sizes, b.Size)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 1 || sizes[0] != int64(len(raw)) {
		t.Fatalf("size-0 box must claim the rest of the buffer: %v", sizes)
	}
}

func TestWalkRejectsMalformed(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"truncated header", make([]byte, 4), "truncated box header"},
		{"size below header", box(t, "free", nil)[:4], ""},
		{"size overruns buffer", append(box(t, "free", nil), 0, 0, 0, 50, 'f', 'r', 'e', 'e'), "overruns"},
	}
	for _, c := range cases {
		// size below header needs a real header claiming too little
		data := c.data
		if c.name == "size below header" {
			data = []byte{0, 0, 0, 4, 'f', 'r', 'e', 'e'}
		}
		err := Walk(data, func(b Box) error { return nil })
		if err == nil {
			t.Errorf("%s: Walk must fail", c.name)
			continue
		}
		if c.want != "" && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %q must mention %q", c.name, err, c.want)
		}
	}
}

func TestChildrenAndChild(t *testing.T) {
	var moov []byte
	moov = AppendBox(moov, "mvhd", []byte("hd"))
	moov = AppendBox(moov, "trak", []byte("video"))
	moov = AppendBox(moov, "mvex", []byte("ex"))

	kids, err := Children(moov)
	if err != nil {
		t.Fatal(err)
	}
	if len(kids) != 3 || kids[0].Type != "mvhd" || kids[1].Type != "trak" || kids[2].Type != "mvex" {
		t.Fatalf("children wrong: %+v", kids)
	}
	// RawBox must return the exact source bytes of a child
	trak, ok := Child(moov, "trak")
	if !ok {
		t.Fatal("Child lost the trak")
	}
	if !bytes.Equal(RawBox(moov, trak), box(t, "trak", []byte("video"))) {
		t.Fatalf("RawBox bytes wrong: % x", RawBox(moov, trak))
	}
	if _, ok := Child(moov, "nope"); ok {
		t.Fatal("Child must not invent boxes")
	}
}

func TestIntegerHelpers(t *testing.T) {
	var b [8]byte
	putBeU32(b[:4], 0xDEADBEEF)
	if beU32(b[:4]) != 0xDEADBEEF {
		t.Fatal("u32 round trip broken")
	}
	putBeU64(b[:], 0x1020304050607080)
	if beU64(b[:]) != 0x1020304050607080 {
		t.Fatal("u64 round trip broken")
	}
	buf := appendU32(nil, 300)
	buf = appendU64(buf, 1<<40)
	if len(buf) != 12 || beU32(buf[:4]) != 300 || beU64(buf[4:]) != 1<<40 {
		t.Fatalf("append helpers broken: % x", buf)
	}
}

// init segment detection: the ftyp + moov + mvex shape is a fragmented
// MP4; anything else — progressive MP4, MPEG-TS, WebM — must answer
// false so the CLI keeps the honest two-file output.
func syntheticMoov(t *testing.T) []byte {
	t.Helper()
	var body []byte
	// mvhd v0 with a plausible tail; the muxer only patches fields
	body = AppendBox(body, "mvhd", make([]byte, 100))
	var trak []byte
	// v0 tkhd: version/flags, creation, modification, then track_ID —
	// which is why the id lives at payload offset 12, not at the front
	tkhd := make([]byte, 84)
	putBeU32(tkhd[12:16], 1)
	trak = AppendBox(trak, "tkhd", tkhd)
	var mdia []byte
	mdhd := make([]byte, 24) // v0: ver/flags + timescale at offset 12
	putBeU32(mdhd[12:16], 90000)
	mdia = AppendBox(mdia, "mdhd", mdhd)
	mdia = AppendBox(mdia, "hdlr", []byte("vide"))
	trak = AppendBox(trak, "mdia", mdia)
	body = AppendBox(body, "trak", trak)
	var mvex []byte
	mvex = AppendBox(mvex, "trex", []byte{0, 0, 0, 0, 0, 0, 0, 1}) // track id 1 at payload[4:8]
	body = AppendBox(body, "mvex", mvex)
	return AppendBox(nil, "moov", body)
}

func TestIsFragmentedMP4(t *testing.T) {
	var init []byte
	init = AppendBox(init, "ftyp", []byte("isom"))
	init = append(init, syntheticMoov(t)...)

	if !IsFragmentedMP4(init) {
		t.Fatal("ftyp + moov with mvex must be detected as fragmented")
	}

	// a progressive moov (no mvex) is the honest refusal case
	var prog []byte
	prog = AppendBox(prog, "ftyp", []byte("isom"))
	var moov []byte
	moov = AppendBox(moov, "mvhd", make([]byte, 100))
	moov = AppendBox(moov, "trak", []byte("x"))
	moov = AppendBox(moov, "stbl", []byte("tables"))
	prog = append(prog, moov...)
	if IsFragmentedMP4(prog) {
		t.Fatal("progressive MP4 must not claim to be fragmented")
	}

	for name, junk := range map[string][]byte{
		"mpeg-ts": {0x47, 0x40, 0x00, 0x10, 0x00, 0x00, 0xb0, 0x0d},
		"webm":    {0x1a, 0x45, 0xdf, 0xa3, 0x00, 0x00, 0x00, 0x00},
		"empty":   {},
	} {
		if IsFragmentedMP4(junk) {
			t.Errorf("%s must not parse as fragmented MP4", name)
		}
	}

	// two tracks in one file: refused, because the muxer would have to
	// guess which trak to keep — the extra trak goes inside the moov
	var multi []byte
	multi = AppendBox(multi, "ftyp", []byte("isom"))
	var kids []byte
	kids = AppendBox(kids, "mvhd", make([]byte, 100))
	kids = AppendBox(kids, "trak", []byte("first"))
	kids = AppendBox(kids, "trak", []byte("second"))
	multi = append(multi, AppendBox(nil, "moov", kids)...)
	if IsFragmentedMP4(multi) {
		t.Fatal("a two-trak moov must be refused")
	}
}

func TestReadInitPositionsStreamAtFragments(t *testing.T) {
	var init []byte
	init = AppendBox(init, "ftyp", []byte("isom"))
	init = append(init, syntheticMoov(t)...)
	frag := box(t, "styp", []byte("msdh"))
	frag = append(frag, box(t, "moof", []byte("f"))...)
	data := append(append([]byte{}, init...), frag...)

	rs := newSliceSeeker(data)
	parsed, err := ReadInit(rs)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.trackID != 1 {
		t.Fatalf("track id is %d, want 1", parsed.trackID)
	}
	if parsed.timescale != 90000 {
		t.Fatalf("timescale is %d, want 90000", parsed.timescale)
	}
	if parsed.end != int64(len(init)) {
		t.Fatalf("init end is %d, want %d", parsed.end, len(init))
	}
	// the reader must be parked at the first fragment box (the styp),
	// header unread, so the fragment indexer sees it
	typ, size, _, err := nextBoxHeader(rs)
	if err != nil {
		t.Fatal(err)
	}
	if typ != "styp" || size != headerLen+4 {
		t.Fatalf("stream parked wrong: %s %d", typ, size)
	}
}
