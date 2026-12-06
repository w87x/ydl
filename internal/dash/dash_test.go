package dash

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The MPD fixture exercises both addressing styles ydl supports:
// SegmentTemplate with a SegmentTimeline (the modern style) and a plain
// fixed-duration template, plus a SegmentList representation.

const fixtureMPD = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT4S" profiles="urn:mpeg:dash:profile:isoff-main:2011">
  <Period id="p0">
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v720" bandwidth="1200000" width="1280" height="720" codecs="avc1.640028">
        <SegmentTemplate timescale="1" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/seg-$Number%03d$.m4s" startNumber="1">
          <SegmentTimeline>
            <S t="0" d="1" r="2"/>
            <S t="3" d="1"/>
          </SegmentTimeline>
        </SegmentTemplate>
      </Representation>
      <Representation id="v360" bandwidth="400000" width="640" height="360" codecs="avc1.4d401e">
        <SegmentTemplate timescale="1" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/seg-$Number%03d$.m4s" startNumber="1" duration="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4">
      <Representation id="a128" bandwidth="128000" codecs="mp4a.40.2">
        <SegmentList duration="1" timescale="1">
          <Initialization sourceURL="a128/init.mp4"/>
          <SegmentURL media="a128/chunk-1.m4s"/>
          <SegmentURL media="a128/chunk-2.m4s"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>
`

func TestParseMPD(t *testing.T) {
	mpd, err := ParseMPD([]byte(fixtureMPD))
	if err != nil {
		t.Fatal(err)
	}
	if mpd.Type != "static" || len(mpd.Periods) != 1 {
		t.Fatalf("mpd header mismatch: %+v", mpd)
	}
	reps := mpd.AllRepresentations()
	if len(reps) != 3 {
		t.Fatalf("want 3 representations, got %d", len(reps))
	}
	rep, _, ok := mpd.FindRepresentation("v720")
	if !ok || rep.Height != 720 || rep.Bandwidth != 1200000 {
		t.Fatalf("representation lookup failed: %+v", rep)
	}
	if d, okDur := mpd.DurationSeconds(); !okDur || d != 4 {
		t.Fatalf("presentation duration: %v %v", d, okDur)
	}
}

func TestSegmentURLsTimeline(t *testing.T) {
	mpd := mustParse(t)
	rep, _, _ := mpd.FindRepresentation("v720")
	segs, err := SegmentURLs(rep, 4)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"v720/init.mp4",
		"v720/seg-001.m4s",
		"v720/seg-002.m4s",
		"v720/seg-003.m4s",
		"v720/seg-004.m4s",
	}
	if len(segs) != len(want) {
		t.Fatalf("want %d segments, got %d: %+v", len(want), len(segs), segs)
	}
	for i, w := range want {
		if segs[i].URL != w {
			t.Errorf("segment %d = %q, want %q", i, segs[i].URL, w)
		}
	}
	if !segs[0].IsInit || segs[1].IsInit {
		t.Fatal("only the first segment is the init segment")
	}
}

func TestSegmentURLsFixedDuration(t *testing.T) {
	mpd := mustParse(t)
	rep, _, _ := mpd.FindRepresentation("v360")
	segs, err := SegmentURLs(rep, 4)
	if err != nil {
		t.Fatal(err)
	}
	// 4 seconds at 1 second per segment, plus the init segment
	if len(segs) != 5 {
		t.Fatalf("want 5 segments, got %d", len(segs))
	}
	if segs[1].URL != "v360/seg-001.m4s" || segs[4].URL != "v360/seg-004.m4s" {
		t.Fatalf("fixed-duration addressing wrong: %+v", segs)
	}
}

func TestSegmentURLsList(t *testing.T) {
	mpd := mustParse(t)
	rep, _, _ := mpd.FindRepresentation("a128")
	segs, err := SegmentURLs(rep, 4)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a128/init.mp4", "a128/chunk-1.m4s", "a128/chunk-2.m4s"}
	if len(segs) != len(want) {
		t.Fatalf("want %d segments, got %d", len(want), len(segs))
	}
	for i, w := range want {
		if segs[i].URL != w {
			t.Errorf("segment %d = %q, want %q", i, segs[i].URL, w)
		}
	}
}

func TestExpandTemplate(t *testing.T) {
	got := ExpandTemplate("seg-$Number%06d$.m4s", "v720", 1200000, 42, 9000)
	if got != "seg-000042.m4s" {
		t.Fatalf("padded number: %q", got)
	}
	got = ExpandTemplate("$RepresentationID$-$Time$-$Bandwidth$", "v720", 1200000, 1, 7)
	if got != "v720-7-1200000" {
		t.Fatalf("variable expansion: %q", got)
	}
}

func TestParseISODuration(t *testing.T) {
	cases := map[string]struct {
		sec  float64
		want bool
	}{
		"PT4S":      {4, true},
		"PT1M30S":   {90, true},
		"PT1H":      {3600, true},
		"PT0H0M30S": {30, true},
		"P1DT2H":    {93600, true},
		"PT2.5S":    {2.5, true},
		"":          {0, false},
		"garbage":   {0, false},
		"PT":        {0, false},
	}
	for in, c := range cases {
		got, ok := parseISODuration(in)
		if ok != c.want || (ok && got != c.sec) {
			t.Errorf("parseISODuration(%q) = %v %v, want %v %v", in, got, ok, c.sec, c.want)
		}
	}
}

func newDASHServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(fixtureMPD))
	})
	// one byte per segment, distinct so ordering is observable
	payload := map[string]string{
		"v720/init.mp4":    "I",
		"v720/seg-001.m4s": "1",
		"v720/seg-002.m4s": "2",
		"v720/seg-003.m4s": "3",
		"v720/seg-004.m4s": "4",
		"a128/init.mp4":    "i",
		"a128/chunk-1.m4s": "a",
		"a128/chunk-2.m4s": "b",
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// the handler above owns the manifest; everything else is a
		// segment served from the map
		if p, ok := payload[strings.TrimPrefix(r.URL.Path, "/")]; ok {
			w.Write([]byte(p))
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestDashRoundTrip(t *testing.T) {
	srv := newDASHServer(t)
	out := filepath.Join(t.TempDir(), "video.mp4")

	var total int64
	d := &Downloader{Client: srv.Client(), Workers: 3}
	if err := d.Download(context.Background(), srv.URL+"/manifest.mpd", "v720", out, func(done, t2 int64) {
		total = t2
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	// init first, then segments in playlist order — the whole point of
	// the ordered writer
	if string(got) != "I1234" {
		t.Fatalf("ordered output mismatch: %q", got)
	}
	if _, err := os.Stat(out + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part file must be renamed away on success")
	}
	// 1200000 bits per second times 4 seconds over 8 = 600000 bytes
	if total != 600000 {
		t.Fatalf("estimated total should be bandwidth-derived, got %d", total)
	}
}

func TestDashAudioListRoundTrip(t *testing.T) {
	srv := newDASHServer(t)
	out := filepath.Join(t.TempDir(), "audio.m4a")
	d := &Downloader{Client: srv.Client(), Workers: 2}
	if err := d.Download(context.Background(), srv.URL+"/manifest.mpd", "a128", out, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "iab" {
		t.Fatalf("segment list output mismatch: %q", got)
	}
}

func TestDashDynamicRefused(t *testing.T) {
	dynamic := strings.Replace(fixtureMPD, `type="static"`, `type="dynamic"`, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(dynamic))
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "live.mp4")
	d := &Downloader{Client: srv.Client()}
	err := d.Download(context.Background(), srv.URL+"/manifest.mpd", "v720", out, nil)
	if err == nil {
		t.Fatal("dynamic MPDs must be refused")
	}
	if !strings.Contains(err.Error(), "dynamic") {
		t.Fatalf("unhelpful refusal: %v", err)
	}
}

func TestDashUnknownRepresentation(t *testing.T) {
	srv := newDASHServer(t)
	out := filepath.Join(t.TempDir(), "x.mp4")
	d := &Downloader{Client: srv.Client()}
	err := d.Download(context.Background(), srv.URL+"/manifest.mpd", "nope", out, nil)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown representation must fail clearly: %v", err)
	}
}

func TestDashSegmentFailureFailsRun(t *testing.T) {
	srv := newDASHServer(t)
	mux := srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("/v720/seg-002.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})

	out := filepath.Join(t.TempDir(), "broken.mp4")
	d := &Downloader{Client: srv.Client(), Workers: 2}
	err := d.Download(context.Background(), srv.URL+"/manifest.mpd", "v720", out, nil)
	if err == nil {
		t.Fatal("a dead segment must fail the run")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("a failed run must not leave a finished file behind")
	}
}

func mustParse(t *testing.T) *MPD {
	t.Helper()
	mpd, err := ParseMPD([]byte(fixtureMPD))
	if err != nil {
		t.Fatal(err)
	}
	return mpd
}
