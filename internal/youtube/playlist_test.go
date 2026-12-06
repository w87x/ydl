package youtube

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/w87x/ydl/internal/extract"
)

// Playlist tests run against two canned browse pages: the first page
// carries playlistVideoRenderer entries plus a continuation token,
// the second (the continuation response) carries playlistPanelVideoRenderer
// entries and no token. Both documented shapes must yield entries in
// order, and the continuation must be followed exactly once.

func playlistFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParseBrowseResponse(t *testing.T) {
	entries, cont := parseBrowseResponse(playlistFixture(t, "playlist_page1.json"))
	if len(entries) != 2 {
		t.Fatalf("page 1 must yield 2 entries, got %d", len(entries))
	}
	if entries[0].ID != "jNQXAC9IVRw" || entries[0].Title != "Me at the zoo" {
		t.Fatalf("first entry wrong: %+v", entries[0])
	}
	if entries[1].ID != "dQw4w9WgXcQ" || entries[1].Title != "Never Gonna Give You Up" {
		t.Fatalf("second entry wrong: %+v", entries[1])
	}
	if cont != "fixture-continuation-token-1" {
		t.Fatalf("continuation token lost: %q", cont)
	}

	entries, cont = parseBrowseResponse(playlistFixture(t, "playlist_page2.json"))
	if len(entries) != 3 {
		t.Fatalf("page 2 must yield 3 entries, got %d", len(entries))
	}
	if entries[0].ID != "9bZkp7q19f0" || entries[0].Title != "Gangnam Style" {
		t.Fatalf("panel entry wrong: %+v", entries[0])
	}
	// simpleText titles are the documented fallback shape
	if entries[1].Title != "Despacito" {
		t.Fatalf("simpleText title lost: %+v", entries[1])
	}
	if cont != "" {
		t.Fatalf("page 2 has no continuation: %q", cont)
	}
}

func TestPlaylistWalksContinuations(t *testing.T) {
	page1 := playlistFixture(t, "playlist_page1.json")
	page2 := playlistFixture(t, "playlist_page2.json")

	var sawBrowseID, sawContinuation bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/browse" {
			t.Errorf("playlist walking must POST /browse, saw %s", r.URL.Path)
		}
		var req browseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		switch {
		case req.BrowseID == "VLPLfixture123":
			sawBrowseID = true
			w.Write(page1)
		case req.Continuation == "fixture-continuation-token-1":
			sawContinuation = true
			w.Write(page2)
		default:
			t.Errorf("unexpected browse request: browseId %q continuation %q", req.BrowseID, req.Continuation)
			http.Error(w, "bad request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client(), Endpoint: srv.URL}
	entries, err := e.Playlist(context.Background(), "https://www.youtube.com/playlist?list=PLfixture123")
	if err != nil {
		t.Fatal(err)
	}
	if !sawBrowseID || !sawContinuation {
		t.Fatalf("the walker must issue both calls: browseID=%v continuation=%v", sawBrowseID, sawContinuation)
	}
	if len(entries) != 5 {
		t.Fatalf("both pages must land in order, got %d entries", len(entries))
	}
	if entries[0].ID != "jNQXAC9IVRw" || entries[4].ID != "unavailable-entry" {
		t.Fatalf("entry order broken: %+v", entries)
	}
}

func TestPlaylistEndpointDerivation(t *testing.T) {
	// the default endpoints share a host and key; a stub override that
	// carries /player must hand its prefix to /browse
	e := &Extractor{Endpoint: "http://stub.test/youtubei/v1/player?key=k"}
	if got := e.browseBase(); got != "http://stub.test/youtubei/v1/browse?key=k" {
		t.Fatalf("browse endpoint derivation wrong: %q", got)
	}
	e = &Extractor{Endpoint: "http://stub.test"}
	if got := e.browseBase(); got != "http://stub.test/browse" {
		t.Fatalf("bare stub derivation wrong: %q", got)
	}
}

func TestPlaylistNeedsListParameter(t *testing.T) {
	e := New()
	_, err := e.Playlist(context.Background(), "https://www.youtube.com/watch?v=jNQXAC9IVRw")
	if err == nil {
		t.Fatal("a watch URL without list= has no playlist to walk")
	}
	if !strings.Contains(err.Error(), "no playlist id") {
		t.Fatalf("unhelpful refusal: %v", err)
	}
}

func TestPlaylistEmptyIsRefused(t *testing.T) {
	// a browse response with no renderers at all: private or deleted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"responseContext":{}}`))
	}))
	defer srv.Close()

	e := &Extractor{Client: srv.Client(), Endpoint: srv.URL}
	_, err := e.Playlist(context.Background(), "https://www.youtube.com/playlist?list=PLprivate")
	if err == nil {
		t.Fatal("an empty playlist must be refused honestly")
	}
	if !strings.Contains(err.Error(), "no entries") {
		t.Fatalf("refusal must say what happened: %v", err)
	}
}

// the extractor must satisfy the registry contract for playlists
var _ extract.PlaylistExtractor = (*Extractor)(nil)
