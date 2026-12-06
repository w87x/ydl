// playlist.go: walking YouTube playlists through InnerTube browse.
// The POST body and the response shape below are the documented ones —
// browseId "VL" + playlist id with the ANDROID client context — and
// the parser is deliberately tolerant about nesting depth: YouTube
// reshuffles its renderer tree every few years, but the renderer
// names (playlistPanelVideoRenderer for watch-side panels,
// playlistVideoRenderer for playlist pages) have been stable for
// years. The tests pin both shapes with fixtures; the sandbox cannot
// reach youtube.com, and a playlist walker that guessed at the shape
// would be untestable here.
package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/w87x/ydl/internal/extract"
)

// browseEndpointPath is the InnerTube browse call. The API key query
// is the same public constant the player call uses.
const browseEndpointPath = "https://www.youtube.com/youtubei/v1/browse?key=" + apiKey

// maxBrowsePages bounds continuation walking. A playlist page carries
// up to a hundred entries; two hundred pages covers twenty thousand
// videos, and past that the honest answer is a refusal, not a loop.
const maxBrowsePages = 200

// Playlist walks one playlist URL: /playlist?list=... or
// watch?v=...&list=... — with a list parameter present the list is
// what gets walked, whatever else the URL carries.
func (e *Extractor) Playlist(ctx context.Context, rawURL string) ([]extract.PlaylistEntry, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("bad URL %s: %w", rawURL, err)
	}
	id := u.Query().Get("list")
	if id == "" {
		return nil, fmt.Errorf("no playlist id (list=...) in %s", rawURL)
	}

	client := e.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	endpoint := e.browseBase()

	var entries []extract.PlaylistEntry
	req := browseRequest{BrowseID: "VL" + id}
	for page := 0; page < maxBrowsePages; page++ {
		body, err := e.postBrowse(ctx, client, endpoint, req)
		if err != nil {
			return nil, err
		}
		got, token := parseBrowseResponse(body)
		entries = append(entries, got...)
		if token == "" {
			if len(entries) == 0 {
				return nil, fmt.Errorf("playlist %s exposed no entries — it may be private or deleted", id)
			}
			return entries, nil
		}
		req = browseRequest{Continuation: token}
	}
	return nil, fmt.Errorf("playlist %s exceeded %d continuation pages — refusing to walk forever", id, maxBrowsePages)
}

// browseRequest is the browse POST body: a context, then either a
// browseId or a continuation token, never both.
type browseRequest struct {
	Context      innertubeContext `json:"context"`
	BrowseID     string           `json:"browseId,omitempty"`
	Continuation string           `json:"continuation,omitempty"`
}

// browseBase derives the browse endpoint from the Endpoint override
// so tests can point one stub server at both calls: the player URL
// hands over its prefix, and a bare stub URL gets /browse appended.
func (e *Extractor) browseBase() string {
	base := e.Endpoint
	if base == "" {
		return browseEndpointPath
	}
	if i := strings.Index(base, "/player"); i >= 0 {
		return base[:i] + "/browse" + base[i+len("/player"):]
	}
	return base + "/browse"
}

// postBrowse runs one browse call with the ANDROID client context.
func (e *Extractor) postBrowse(ctx context.Context, client *http.Client, endpoint string, req browseRequest) ([]byte, error) {
	req.Context = innertubeContext{
		Client: innertubeClient{
			ClientName:    "ANDROID",
			ClientVersion: "19.09.37",
			Hl:            "en",
			Gl:            "US",
			Extra:         clients[0].Context,
		},
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("browse %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("browse %s: status %s", endpoint, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

// parseBrowseResponse collects the playlist entries and the
// continuation token from a browse payload. The tree is walked
// recursively for the renderer names rather than pinned to one path.
func parseBrowseResponse(data []byte) (entries []extract.PlaylistEntry, cont string) {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, ""
	}
	walkObjects(root, func(key string, obj map[string]any) {
		switch key {
		case "playlistPanelVideoRenderer", "playlistVideoRenderer":
			if ent, ok := entryFromRenderer(obj); ok {
				entries = append(entries, ent)
			}
		case "continuationItemRenderer":
			if token := continuationToken(obj); token != "" {
				cont = token
			}
		}
	})
	return entries, cont
}

// walkObjects visits every object in a decoded JSON tree, keyed by the
// field name that held it. Arrays preserve their order, so entries
// come out in playlist order even though object keys do not sort.
func walkObjects(v any, fn func(key string, obj map[string]any)) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			switch c := child.(type) {
			case map[string]any:
				fn(k, c)
				walkObjects(c, fn)
			case []any:
				walkObjects(c, fn)
			}
		}
	case []any:
		for _, item := range t {
			walkObjects(item, fn)
		}
	}
}

// entryFromRenderer pulls the video id and title out of one playlist
// entry renderer. Titles arrive as runs of text; the first run carries
// the whole title in practice.
func entryFromRenderer(obj map[string]any) (extract.PlaylistEntry, bool) {
	id, _ := obj["videoId"].(string)
	if id == "" {
		return extract.PlaylistEntry{}, false
	}
	var title string
	if t, ok := obj["title"].(map[string]any); ok {
		if runs, ok := t["runs"].([]any); ok && len(runs) > 0 {
			if first, ok := runs[0].(map[string]any); ok {
				title, _ = first["text"].(string)
			}
		}
		if title == "" {
			title, _ = t["simpleText"].(string)
		}
	}
	return extract.PlaylistEntry{
		ID:    id,
		Title: title,
		URL:   "https://www.youtube.com/watch?v=" + id,
	}, true
}

// continuationToken digs the token out of a continuationItemRenderer.
func continuationToken(obj map[string]any) string {
	endpoint, _ := obj["continuationEndpoint"].(map[string]any)
	if endpoint == nil {
		return ""
	}
	command, _ := endpoint["continuationCommand"].(map[string]any)
	if command == nil {
		return ""
	}
	token, _ := command["token"].(string)
	return token
}
