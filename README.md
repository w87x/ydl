# ydl

A native Go media downloader. Zero external processes, no Python, no yt-dlp, no ffmpeg — the extraction, the protocol engines (plain HTTP, HLS with AES-128, DASH) and the download logic are all implemented in the Go standard library.

## Why native

Most Go front ends to video sites are wrappers that shell out to yt-dlp. Wrapping works, but it means the interesting parts — parsing manifests, decrypting segments, resuming downloads, picking formats — all live in a separate process owned by someone else. ydl is the other bet: implement the downloader core natively and keep every layer inspectable, testable and dependency-free.

## Honest scope

yt-dlp has 1400+ extractors and years of accumulated reverse engineering. ydl v0.1 does not pretend to parity. It ships the real architecture — the extractor registry, the format model, three download engines — plus native extractors for the highest-value targets, structured so extractors grow incrementally.

**Works natively in v0.1:**

- YouTube — metadata and stream URLs through the InnerTube API (the JSON API the official players use), with ANDROID, IOS and WEB client fallbacks and the standard itag table. watch?v=, youtu.be/, shorts/, embed/ and live/ URL shapes.
- Dailymotion — the public Graph API, whose qualities map carries one HLS manifest per resolution.
- Direct media files — .mp4 .m4v .webm .mkv .mov .mp3 .m4a .ogg .opus .wav .flac, probed by HEAD (with a Range GET fallback).
- Any .m3u8 URL — full HLS engine: master playlist selection, media playlist parsing, AES-128-CBC segment decryption with explicit or sequence-derived IVs, byte ranges, concurrent segment workers writing in order.
- Any .mpd URL — DASH engine: SegmentTemplate with $Number$ and $Time$ (including SegmentTimeline and printf-style widths), SegmentList, static profiles only.

**Honest limitations:**

- YouTube signature deciphering is not implemented. When a client returns ciphered URLs, ydl tries the next client; when every client ciphers, it fails with a clear error naming the limitation. This is on the roadmap.
- YouTube playlists are refused politely (point ydl at a single video).
- Native remux of a video+audio pair is a v0.2 goal. ydl downloads adaptive pairs as two files (.video/.audio suffixes) and says so — concatenating MP4 tracks naively produces broken files, and shipping that would be worse than two honest files. Join them with ffmpeg if you need one file.
- Live streams (HLS without EXT-X-ENDLIST, dynamic MPDs) are refused rather than downloaded forever.
- HLS output is the raw MPEG-TS stream (.ts). Remuxing to MP4 is part of the v0.2 remux goal.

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
| `--list`, `-l` | print the condensed format table instead of downloading |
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
ydl --list https://cdn.example/lecture.m3u8
ydl https://cdn.example/files/podcast.mp3
```

Selection policy: a muxed format (picture and sound in one file) wins when one fits the quality cap; otherwise the best video-only format pairs with the best audio-only format, downloaded as two files; `--audio` takes the best audio-only format outright.

Progress is one line on stderr (percent, speed, ETA), rewritten in place, followed by `saved: PATH` on success.

## Layout

- `internal/extract` — the video/format model, the extractor registry and the selection policy
- `internal/youtube` — InnerTube extractor with the itag table
- `internal/dailymotion` — Graph API extractor
- `internal/generic` — direct media, m3u8 and mpd URLs
- `internal/hls` — m3u8 parser and the concurrent AES-128 segment engine
- `internal/dash` — MPD parser and the segment template engine
- `internal/download` — plain HTTP engine: range resume, retries, progress

Tests run entirely on local fixtures and httptest servers — no live network.

## License

MIT — see LICENSE.
