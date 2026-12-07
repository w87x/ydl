# ydl

A native Go media downloader. Zero external processes, no Python, no yt-dlp, no ffmpeg — the extraction, the protocol engines (plain HTTP, HLS with AES-128, DASH), the format selection and the MP4 remuxer are all implemented in the Go standard library.

## Why native

Most Go front ends to video sites are wrappers that shell out to yt-dlp. Wrapping works, but it means the interesting parts — parsing manifests, decrypting segments, resuming downloads, picking formats, merging tracks — all live in a separate process owned by someone else. ydl is the other bet: implement the downloader core natively and keep every layer inspectable, testable and dependency-free.

## Honest scope

yt-dlp has 1400+ extractors and years of accumulated reverse engineering. ydl v0.4 does not pretend to parity. It ships the real architecture — the extractor registry, the format model, three download engines, a fragmented-MP4 remuxer, a library API — plus native extractors for the highest-value targets, structured so extractors grow incrementally.

**Works natively in v0.4:**

- YouTube — metadata and stream URLs through the InnerTube API (the JSON API the official players use), with ANDROID, IOS and WEB client fallbacks and the standard itag table. watch?v=, youtu.be/, shorts/, embed/ and live/ URL shapes.
- YouTube playlists — `--playlist` walks /playlist?list=... and watch?v=...&list=... URLs through the InnerTube browse endpoint, following continuation pages; per-entry failures are reported at the end and do not abort the run. Without the flag, a playlist URL still resolves to the single video it names.
- Native remux — when a selected video+audio pair is two fragmented MP4 files (the shape DASH representations almost always ship), ydl merges them into one playable .mp4: a merged moov with both traks, fragments interleaved in decode-time order, movie-fragment sequence numbers and trun data offsets rewritten byte-accurately. No ffmpeg, no external tools.
- Subtitle listing — `--info` shows the available caption language codes when the extractor provides them (YouTube player responses carry them).
- Dailymotion — the public Graph API, whose qualities map carries one HLS manifest per resolution.
- Rutube — the play-options API (the call the site player makes, page Referer included) answers metadata and an HLS master; every rendition becomes a format, CDN duplicates deduped. DRM-protected and region-locked videos refuse with an explanation.
- VK Video — the al_video.php payload endpoint (the AJAX call the site player makes; no session for public videos) answers direct MP4 renditions, an HLS master for live, and caption tracks. The response is windows-1251 and the package carries its own decoder, stdlib-only. Videos that need a login, or were removed, refuse with the site message. Page, embed and z= share deep-link URL shapes on vk.com, vk.ru and vkvideo.ru.
- Vimeo — the player config endpoint: direct MP4 renditions when the upload carries them, otherwise the adaptive HLS master (variant URIs resolved against the manifest base). DRM-protected, live and paid videos refuse honestly.
- Direct media files — .mp4 .m4v .webm .mkv .mov .mp3 .m4a .ogg .opus .wav .flac, probed by HEAD (with a Range GET fallback).
- Any .m3u8 URL — full HLS engine: master playlist selection, media playlist parsing, AES-128-CBC segment decryption with explicit or sequence-derived IVs, byte ranges, concurrent segment workers writing in order.
- Any .mpd URL — DASH engine: SegmentTemplate with $Number$ and $Time$ (including SegmentTimeline and printf-style widths), SegmentList, static profiles only.
- A library API — `ydl.Probe`, `ydl.Download`, `ydl.Playlist` and `ydl.Supported` (see below); the CLI is a thin consumer of it, so anything the command line can do, an embedding program can do.

**Honest limitations:**

- YouTube signature deciphering is not implemented. When a client returns ciphered URLs, ydl tries the next client; when every client ciphers, it fails with a clear error naming the limitation. This is on the roadmap.
- The remuxer only merges fragmented MP4 pairs. HLS output stays the raw MPEG-TS stream (.ts), WebM and progressive MP4 pairs stay two files with .video/.audio suffixes — ydl says so instead of gluing containers into broken output.
- Encrypted DASH (CENC, saiz/saio fragments) is refused by the remuxer; its auxiliary offset tables are not rewritten.
- Live streams (HLS without EXT-X-ENDLIST, dynamic MPDs) are refused rather than downloaded forever.
- Subtitles are listed, not downloaded. Fetching timedtext tracks is a later goal.

## Install

```
go install github.com/w87x/ydl/cmd/ydl@latest
```

No yt-dlp, no Python, no other binaries required. Proxy environments are honored through the standard `http_proxy` / `https_proxy` variables.

## Library use

```go
import "github.com/w87x/ydl"

v, _ := ydl.Probe(ctx, "https://rutube.ru/video/…/")     // metadata + formats
res, _ := ydl.Download(ctx, url, ydl.Options{           // pick + save
    Quality: 720, Out: "/tmp/",
}, func(done, total int64) { … })                        // progress
```

`Download` returns the files it wrote and whether it remuxed an adaptive pair natively. The registry, extractors and engines live in `internal/`; the public types in the root package are the stable surface.

## Usage

```
ydl [flags] URL [URL...]
```

| flag | meaning |
| --- | --- |
| `--quality N` | cap video height in pixels (e.g. 720) |
| `--audio` | audio only |
| `--playlist` | walk a playlist URL and process every entry |
| `--list`, `-l` | print the condensed format table (or the playlist entries) instead of downloading |
| `--info` | print metadata instead of downloading |
| `--format ID` | download exactly this format id |
| `--out PATH` | output directory or file name |
| `--concurrent N` | segment download workers (default 4) |
| `--version` | print version |

Examples:

```
ydl https://www.youtube.com/watch?v=dQw4w9WgXcQ
ydl --quality 720 --out ~/videos URL
ydl --audio https://youtu.be/dQw4w9WgXcQ
ydl --playlist https://www.youtube.com/playlist?list=PL...
ydl --playlist --list https://www.youtube.com/watch?v=...&list=...
ydl --list https://cdn.example/lecture.m3u8
ydl https://cdn.example/files/podcast.mp3
```

Selection policy: a muxed format (picture and sound in one file) wins when one fits the quality cap; otherwise the best video-only format pairs with the best audio-only format, downloaded as two files and remuxed into one .mp4 when both tracks are fragmented MP4; `--audio` takes the best audio-only format outright.

Progress is one line on stderr (percent, speed, ETA), rewritten in place, followed by `saved: PATH` on success.

## Layout

- `internal/extract` — the video/format model, the extractor registry, playlists contract and the selection policy
- `internal/youtube` — InnerTube extractor with the itag table and playlist walking
- `internal/dailymotion` — Graph API extractor
- `internal/rutube` — play-options API extractor
- `internal/vimeo` — player-config extractor
- `internal/vk` — VK Video payload extractor with a windows-1251 decoder
- `internal/generic` — direct media, m3u8 and mpd URLs
- `internal/hls` — m3u8 parser and the concurrent AES-128 segment engine
- `internal/dash` — MPD parser and the segment template engine
- `internal/mp4` — ISO box reader/writer, fragmented-MP4 detection and the native remuxer
- `internal/download` — plain HTTP engine: range resume, retries, progress
- `cmd/ydl` — the command line, a thin consumer of the root package

Tests run entirely on local fixtures and httptest servers — no live network.

## License

MIT — see LICENSE.
