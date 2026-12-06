package extract

import (
	"context"
	"errors"
	"testing"
)

// The selection tests pin the policy, not the sites: muxed first under the
// cap, adaptive pair when no muxed fits, audio mode, explicit id. Any
// future extractor gets this behavior for free by filling the model.

func TestPickMuxedPreferred(t *testing.T) {
	formats := []Format{
		{FormatID: "audio-1", Ext: "m4a", URL: "u-audio", ACodec: "mp4a.40.2", Filesize: 3000},
		{FormatID: "137", Ext: "mp4", URL: "u-1080", Height: 1080, VCodec: "avc1"},
		{FormatID: "18", Ext: "mp4", URL: "u-360", Height: 360, VCodec: "avc1", ACodec: "mp4a.40.2", Filesize: 9000},
		{FormatID: "136", Ext: "mp4", URL: "u-720", Height: 720, VCodec: "avc1"},
	}
	got, err := Pick(formats, Request{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].FormatID != "18" {
		t.Fatalf("want muxed 18, got %+v", got)
	}
}

func TestPickRespectsQualityCap(t *testing.T) {
	formats := []Format{
		{FormatID: "22", Ext: "mp4", URL: "u-720", Height: 720, VCodec: "avc1", ACodec: "mp4a"},
		{FormatID: "18", Ext: "mp4", URL: "u-360", Height: 360, VCodec: "avc1", ACodec: "mp4a"},
	}
	got, err := Pick(formats, Request{QualityCap: 480})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].FormatID != "18" {
		t.Fatalf("want 18 under a 480 cap, got %+v", got)
	}
}

func TestPickAdaptivePair(t *testing.T) {
	formats := []Format{
		{FormatID: "140", Ext: "m4a", URL: "u-audio-small", ACodec: "mp4a.40.2", Filesize: 3000},
		{FormatID: "251", Ext: "webm", URL: "u-audio-big", ACodec: "opus", Filesize: 5000},
		{FormatID: "137", Ext: "mp4", URL: "u-1080", Height: 1080, VCodec: "avc1"},
		{FormatID: "136", Ext: "mp4", URL: "u-720", Height: 720, VCodec: "avc1"},
	}
	got, err := Pick(formats, Request{QualityCap: 720})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].FormatID != "136" || got[1].FormatID != "251" {
		t.Fatalf("want pair 136+251, got %+v", got)
	}
}

func TestPickAudioOnly(t *testing.T) {
	formats := []Format{
		{FormatID: "18", Ext: "mp4", URL: "u-360", Height: 360, VCodec: "avc1", ACodec: "mp4a"},
		{FormatID: "139", Ext: "m4a", URL: "u-a48", ACodec: "mp4a.40.2", Filesize: 1000},
		{FormatID: "140", Ext: "m4a", URL: "u-a128", ACodec: "mp4a.40.2", Filesize: 2600},
	}
	got, err := Pick(formats, Request{AudioOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].FormatID != "140" {
		t.Fatalf("want audio 140, got %+v", got)
	}
}

func TestPickExplicitFormatID(t *testing.T) {
	formats := []Format{
		{FormatID: "18", Ext: "mp4", URL: "u-360", Height: 360, VCodec: "avc1", ACodec: "mp4a"},
		{FormatID: "160", Ext: "mp4", URL: "u-144", Height: 144, VCodec: "avc1"},
	}
	got, err := Pick(formats, Request{FormatID: "160"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].FormatID != "160" {
		t.Fatalf("want explicit 160, got %+v", got)
	}
}

func TestPickErrors(t *testing.T) {
	if _, err := Pick([]Format{}, Request{}); err == nil {
		t.Fatal("want an error for an empty catalog")
	}
	if _, err := Pick([]Format{{FormatID: "18", URL: "u", VCodec: "avc1", ACodec: "mp4a"}}, Request{FormatID: "999"}); err == nil {
		t.Fatal("want an error for an unknown id")
	}
}

func TestRegistryFirstMatchWins(t *testing.T) {
	saved := extractors
	defer func() { extractors = saved }()

	spec := stubExtractor{suit: func(string) bool { return true }}
	gen := stubExtractor{suit: func(string) bool { return true }}
	extractors = []Extractor{&spec, &gen}

	got := Find("https://example.com/x")
	if got != Extractor(&spec) {
		t.Fatal("first registered extractor must win")
	}
}

type stubExtractor struct {
	suit func(string) bool
}

func (s *stubExtractor) Suitable(url string) bool { return s.suit(url) }
func (s *stubExtractor) Extract(ctx context.Context, url string) (*Video, error) {
	return nil, errors.New("not implemented")
}
