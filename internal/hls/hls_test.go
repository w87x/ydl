package hls

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The HLS tests build a real mini CDN out of httptest: a master playlist,
// two media playlists, an AES-128 key, encrypted segments and a byterange
// resource. The round trip proves the parser, the worker pool, the
// ordering writer and the decryption all line up — against real HTTP,
// without leaving localhost.

var hlsKey = []byte("0123456789abcdef")

// padTo pads a prefix to an AES block boundary; HLS AES-128 segments are
// always whole blocks, so the fixtures must be too.
func padTo(s string, n int) []byte {
	b := []byte(s)
	for len(b) < n {
		b = append(b, '_')
	}
	return b
}

// The plaintexts behind the encrypted fixtures; the round trip asserts
// against these exact bytes.
var (
	plainSeg0 = padTo("segment-zero-payload-", 48)
	plainSeg1 = padTo("segment-one-payload-", 64)
	plainSeg2 = padTo("segment-two-plaintext", 32)
)

func cbcEncrypt(key, iv, plain []byte) []byte {
	block, _ := aes.NewCipher(key)
	padded := make([]byte, len(plain))
	copy(padded, plain)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

func seqIV(seq int64) []byte {
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], uint64(seq))
	return iv
}

const media720 = `#EXTM3U
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:5
#EXT-X-KEY:METHOD=AES-128,URI="key.bin"
#EXTINF:4.0,
seg0.bin
#EXT-X-BYTERANGE:64@0
segs.bin
#EXT-X-KEY:METHOD=NONE
#EXTINF:4.0,
seg2.bin
#EXT-X-ENDLIST
`

const master = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=500000,RESOLUTION=640x360,CODECS="avc1.42E01E, mp4a.40.2"
media360.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1500000,RESOLUTION=1280x720,CODECS="avc1.640028, mp4a.40.2"
media720.m3u8
`

const media360 = `#EXTM3U
#EXT-X-TARGETDURATION:4
#EXTINF:4.0,
seg360.bin
#EXT-X-ENDLIST
`

func newHLSServer(t *testing.T) (*httptest.Server, map[string]int) {
	t.Helper()
	hits := map[string]int{}
	mux := http.NewServeMux()

	// segment zero: 48 bytes of plaintext, encrypted with the
	// sequence-derived IV (media sequence 5, index 0)
	c0 := cbcEncrypt(hlsKey, seqIV(5), plainSeg0)
	// segment one rides inside segs.bin as a byte range, IV seq 6
	c1 := cbcEncrypt(hlsKey, seqIV(6), plainSeg1)
	// segment two is plaintext — the EXT-X-KEY:METHOD=NONE line must
	// clear the key state

	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		hits["master"]++
		w.Write([]byte(master))
	})
	mux.HandleFunc("/media360.m3u8", func(w http.ResponseWriter, r *http.Request) {
		hits["media360"]++
		w.Write([]byte(media360))
	})
	mux.HandleFunc("/media720.m3u8", func(w http.ResponseWriter, r *http.Request) {
		hits["media720"]++
		w.Write([]byte(media720))
	})
	mux.HandleFunc("/key.bin", func(w http.ResponseWriter, r *http.Request) {
		hits["key"]++
		w.Write(hlsKey)
	})
	mux.HandleFunc("/seg0.bin", func(w http.ResponseWriter, r *http.Request) {
		w.Write(c0)
	})
	mux.HandleFunc("/segs.bin", func(w http.ResponseWriter, r *http.Request) {
		// the byte range must slice out exactly c1, not the junk
		w.Write(append(append([]byte{}, c1...), []byte("trailing junk that is not media")...))
	})
	mux.HandleFunc("/seg2.bin", func(w http.ResponseWriter, r *http.Request) {
		w.Write(plainSeg2)
	})
	mux.HandleFunc("/seg360.bin", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("tiny 360p content"))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, hits
}

func TestHLSRoundTripEncrypted(t *testing.T) {
	srv, hits := newHLSServer(t)
	out := filepath.Join(t.TempDir(), "out.ts")

	d := &Downloader{Client: srv.Client(), Workers: 2}
	if err := d.Download(context.Background(), srv.URL+"/master.m3u8", out, 720, nil); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	want := string(plainSeg0) + string(plainSeg1) + string(plainSeg2)
	if string(got) != want {
		t.Fatalf("round trip mismatch:\n got %q\nwant %q", got, want)
	}
	if _, err := os.Stat(out + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part file must be renamed away on success")
	}
	if hits["key"] != 1 {
		t.Fatalf("key must be fetched once, saw %d", hits["key"])
	}
}

func TestHLSMasterCapSelection(t *testing.T) {
	srv, hits := newHLSServer(t)
	out := filepath.Join(t.TempDir(), "capped.ts")

	// a 480 cap must pick the 360 variant, not the taller 720 one
	d := &Downloader{Client: srv.Client(), Workers: 2}
	if err := d.Download(context.Background(), srv.URL+"/master.m3u8", out, 480, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "tiny 360p content" {
		t.Fatalf("expected the 360 variant under the cap, got %q", got)
	}
	if hits["media720"] != 0 {
		t.Fatal("the 720 variant must not be fetched under a 480 cap")
	}
}

func TestHLSLivePlaylistRefused(t *testing.T) {
	live := "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.bin\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(live))
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "live.ts")
	d := &Downloader{Client: srv.Client(), Workers: 1}
	err := d.Download(context.Background(), srv.URL+"/media.m3u8", out, 0, nil)
	if err == nil {
		t.Fatal("live playlists must be refused")
	}
	if !strings.Contains(err.Error(), "live stream") {
		t.Fatalf("unhelpful refusal: %v", err)
	}
}

func TestHLSProgressReported(t *testing.T) {
	srv, _ := newHLSServer(t)
	out := filepath.Join(t.TempDir(), "prog.ts")

	var lastDone int64
	var calls int
	d := &Downloader{Client: srv.Client(), Workers: 2}
	if err := d.Download(context.Background(), srv.URL+"/media360.m3u8", out, 0, func(done, total int64) {
		calls++
		lastDone = done
	}); err != nil {
		t.Fatal(err)
	}
	if calls == 0 || lastDone != int64(len("tiny 360p content")) {
		t.Fatalf("progress not reported honestly: calls=%d done=%d", calls, lastDone)
	}
}

func TestDecryptSegmentExplicitIV(t *testing.T) {
	plain := padTo("explicit iv plaintext", 32)
	iv := []byte("0123456789abcdef")
	cipherText := cbcEncrypt(hlsKey, iv, plain)

	seg := Segment{URI: "seg.bin", Seq: 99, Key: &Key{Method: "AES-128", URI: "key.bin", IV: iv}}
	got, err := decryptSegment(seg, cipherText, func(string) ([]byte, error) { return hlsKey, nil })
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("explicit IV decrypt mismatch: %q", got)
	}
}

func TestDecryptSegmentRejectsUnaligned(t *testing.T) {
	seg := Segment{URI: "seg.bin", Seq: 1, Key: &Key{Method: "AES-128", URI: "key.bin"}}
	if _, err := decryptSegment(seg, []byte("10 bytes.."), func(string) ([]byte, error) { return hlsKey, nil }); err == nil {
		t.Fatal("unaligned segments must be refused, silently corrupting is worse")
	}
}

func TestParseAttrs(t *testing.T) {
	attrs := parseAttrs(`METHOD=AES-128,URI="key.bin?token=a,b",IV=0x1a`)
	if attrs["METHOD"] != "AES-128" || attrs["URI"] != "key.bin?token=a,b" || attrs["IV"] != "0x1a" {
		t.Fatalf("attribute parsing must survive quoted commas: %v", attrs)
	}
}

func TestParseMediaSequencesAndKeys(t *testing.T) {
	mp, err := ParseMedia([]byte(media720))
	if err != nil {
		t.Fatal(err)
	}
	if len(mp.Segments) != 3 {
		t.Fatalf("want 3 segments, got %d", len(mp.Segments))
	}
	if mp.Live {
		t.Fatal("an ENDLIST playlist is not live")
	}
	for i, want := range []int64{5, 6, 7} {
		if mp.Segments[i].Seq != want {
			t.Errorf("segment %d seq = %d, want %d", i, mp.Segments[i].Seq, want)
		}
	}
	if mp.Segments[0].Key == nil || mp.Segments[1].Key == nil {
		t.Fatal("the AES key must apply to the first two segments")
	}
	if mp.Segments[2].Key != nil {
		t.Fatal("EXT-X-KEY:METHOD=NONE must clear the key state")
	}
	if mp.Segments[1].Offset != 0 || mp.Segments[1].Length != 64 {
		t.Fatalf("byterange parse: %+v", mp.Segments[1])
	}
}

func TestParseMaster(t *testing.T) {
	mp, err := ParseMaster([]byte(master))
	if err != nil {
		t.Fatal(err)
	}
	if len(mp.Variants) != 2 {
		t.Fatalf("want 2 variants, got %d", len(mp.Variants))
	}
	v := mp.Variants[1]
	if v.Bandwidth != 1500000 || v.Width != 1280 || v.Height != 720 {
		t.Fatalf("variant parse: %+v", v)
	}
	if !strings.Contains(v.Codecs, "mp4a.40.2") {
		t.Fatalf("quoted codecs must keep their commas: %q", v.Codecs)
	}
}

func TestIsMaster(t *testing.T) {
	if !IsMaster([]byte(master)) {
		t.Fatal("master detection failed")
	}
	if IsMaster([]byte(media720)) {
		t.Fatal("media playlist misdetected as master")
	}
}

func TestParseIV(t *testing.T) {
	iv := parseIV("0x0000000000000000000000000000000a")
	if iv == nil || iv[15] != 0x0a {
		t.Fatalf("iv parse: %v", iv)
	}
	if parseIV("not hex") != nil {
		t.Fatal("garbage IV must yield nil, not a panic")
	}
}

func TestFetchRangeSlicesLocally(t *testing.T) {
	body := []byte("0123456789abcdefghij")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer srv.Close()

	d := &Downloader{Client: srv.Client()}
	got, err := d.fetchRange(context.Background(), srv.Client(), srv.URL, 4, 6)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "456789" {
		t.Fatalf("range slice mismatch: %q", got)
	}
	if _, err := d.fetchRange(context.Background(), srv.Client(), srv.URL, 18, 6); err == nil {
		t.Fatal("ranges beyond the body must fail")
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	return u
}

func TestResolveRelative(t *testing.T) {
	base := mustURL(t, "https://cdn.example/live/master.m3u8")
	if resolve(base, "seg0.bin") != "https://cdn.example/live/seg0.bin" {
		t.Fatal("relative resolution against a file path is wrong")
	}
	if resolve(base, "https://other.example/x") != "https://other.example/x" {
		t.Fatal("absolute URLs must pass through")
	}
	if got := resolve(mustURL(t, "https://cdn.example/live/"), "seg0.bin"); got != "https://cdn.example/live/seg0.bin" {
		t.Fatalf("directory base resolution wrong: %s", got)
	}
}

func TestSegmentErrorCancelsRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Write([]byte(media360))
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "fail.ts")
	d := &Downloader{Client: srv.Client(), Workers: 2}
	err := d.Download(context.Background(), srv.URL+"/media.m3u8", out, 0, nil)
	if err == nil {
		t.Fatal("a broken segment must fail the download")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("a failed run must not leave a finished file behind")
	}
}
