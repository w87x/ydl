# ydl

A native Go media downloader. Zero external processes, no Python, no yt-dlp, no ffmpeg — the extraction, the protocol engines (plain HTTP, HLS with AES-128, DASH), the format selection and the MP4 remuxer are all implemented in the Go standard library.

## Why native

Most Go front ends to video sites are wrappers that shell out to yt-dlp. Wrapping works, but it means the interesting parts — parsing manifests, decrypting segments, resuming downloads, picking formats, merging tracks — all live in a separate process owned by someone else. ydl is the other bet: implement the downloader core natively and keep every layer inspectable, testable and dependency-free.

## Honest scope

yt-dlp has 1400+ extractors and years of accumulated reverse engineering. ydl v0.2 does not pretend to parity. It ships the real architecture — the extractor registry, the format model, three download engines, a fragmented-MP4 remuxer — plus native extractors for the highest-value targets, structured so extractors grow incrementally.

**Works natively in v0.2:**

- YouTube — metadata and stream URLs through the InnerTube API (the JSON API the official players use), with ANDROID, IOS and WEB client fallbacks and the standard itag table. watch?v=, youtu.be/, shorts/, embed/ and live/ URL shapes.
- YouTube playlists — `--playlist` walks /playlist?list=... and watch?v=...&list=... URLs through the InnerTube browse endpoint, following continuation pages; per-entry failures are reported at the end and do not abort the run. Without the flag, a playlist URL still resolves to the single video it names.
- Native remux — when a selected video+audio pair is two fragmented MP4 files (the shape DASH representations almost always ship), ydl merges them into one playable .mp4: a merged moov with both traks, fragments interleaved in decode-time order, movie-fragment sequence numbers and trun data offsets rewritten byte-accurately. No ffmpeg, no external tools.
- Subtitle listing — `--info` shows the available caption language codes when the extractor provides them (YouTube player responses carry them).
- Dailymotion — the public Graph API, whose qualities map carries one HLS manifest per resolution.
- Direct media files — .mp4 .m4v .webm .mkv .mov .mp3 .m4a .ogg .opus .wav .flac, probed by HEAD (with a Range GET fallback).
- Any .m3u8 URL — full HLS engine: master playlist selection, media playlist parsing, AES-128-CBC segment decryption with explicit or sequence-derived IVs, byte ranges, concurrent segment workers writing in order.
- Any .mpd URL — DASH engine: SegmentTemplate with $Number$ and $Time$ (including SegmentTimeline and printf-style widths), SegmentList, static profiles only.

**Honest limitations:**

- YouTube signature deciphering is not implemented. When a client returns ciphered URLs, ydl tries the next client; when every client ciphers, it fails with a clear error naming the limitation. This is on the roadmap.
- The remuxer only merges fragmented MP4 pairs. HLS output stays the raw MPEG-TS stream (.ts), WebM and progressive MP4 pairs stay two files with .video/.audio suffixes — ydl says so instead of gluing containers into broken output.
- Encrypted DASH (CENC, saiz/saio fragments) is refused by the remuxer; its auxiliary offset tables are not rewritten.
- Live streams (HLS without EXT-X-ENDLIST, dynamic MPDs) are refused rather than downloaded forever.
- Subtitles are listed, not downloaded. Fetching timedtext tracks is a later goal.

## Install

```
go install github.com/w87x/ydl@latest
```

No yt-dlp, no Python, no other binaries required. Proxy environments are honored through the standard `http_proxy` / `https_proxy` variables.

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
- `internal/generic` — direct media, m3u8 and mpd URLs
- `internal/hls` — m3u8 parser and the concurrent AES-128 segment engine
- `internal/dash` — MPD parser and the segment template engine
- `internal/mp4` — ISO box reader/writer, fragmented-MP4 detection and the native remuxer
- `internal/download` — plain HTTP engine: range resume, retries, progress

Tests run entirely on local fixtures and httptest servers — no live network.

## License

MIT — see LICENSE.
