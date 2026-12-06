// Package hls is the native HLS engine: a hand-written m3u8 parser plus
// a concurrent, order-preserving segment downloader with AES-128-CBC
// segment decryption. No external processes, no ffmpeg.
package hls

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sync"

	"github.com/w87x/ydl/internal/download"
)

// Downloader fetches an HLS stream into a single output file.
type Downloader struct {
	Client  *http.Client
	Workers int
}

// Download resolves playlistURL (a master or media playlist), picks the
// best variant no taller than cap when the playlist is a master, and
// writes the stream — segments decrypted and in order — into outPath.
//
// Concurrency and ordering are solved separately: workers fetch whatever
// is ready while a single writer emits strictly in playlist order, because
// a media stream is a sequence, not a pile of bytes.
func (d *Downloader) Download(ctx context.Context, playlistURL, outPath string, cap int, progress download.Progress) error {
	client := d.Client
	if client == nil {
		client = http.DefaultClient
	}
	workers := d.Workers
	if workers < 1 {
		workers = 4
	}

	mediaURL, media, err := d.resolvePlaylist(ctx, client, playlistURL, cap)
	if err != nil {
		return err
	}
	if media.Live {
		return fmt.Errorf("%s is a live stream (no EXT-X-ENDLIST) — live capture is not supported yet, and ydl refuses to download forever", mediaURL)
	}
	if len(media.Segments) == 0 {
		return fmt.Errorf("playlist %s has no segments", mediaURL)
	}

	base, err := url.Parse(mediaURL)
	if err != nil {
		return err
	}

	// keys are fetched once and cached: every segment protected by the
	// same EXT-X-KEY shares the bytes, and re-fetching per segment is
	// pure waste
	var keyMu sync.Mutex
	keyCache := map[string][]byte{}
	fetchKey := func(uri string) ([]byte, error) {
		keyMu.Lock()
		defer keyMu.Unlock()
		if k, ok := keyCache[uri]; ok {
			return k, nil
		}
		k, err := download.Fetch(ctx, client, resolve(base, uri))
		if err != nil {
			return nil, err
		}
		keyCache[uri] = k
		return k, nil
	}

	partPath := outPath + ".part"
	f, err := os.Create(partPath)
	if err != nil {
		return err
	}
	defer os.Remove(partPath) // a no-op on success; the rename moves the name away

	// the first failure cancels the remaining work instead of paying
	// for the whole stream before reporting the problem
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		index int
		data  []byte
		err   error
	}
	jobs := make(chan int)
	results := make(chan result, workers)

	// one writer emits strictly in playlist order regardless of which
	// worker finishes first. it drains until the channel closes so
	// workers can never block on a dead reader.
	writeDone := make(chan error, 1)
	go func() {
		var writeErr error
		var written int64
		next := 0
		pending := map[int][]byte{}
		for r := range results {
			if r.err != nil {
				if writeErr == nil {
					writeErr = r.err
					cancel()
				}
				continue
			}
			pending[r.index] = r.data
			for {
				data, ok := pending[next]
				if !ok {
					break
				}
				if _, err := f.Write(data); err != nil {
					if writeErr == nil {
						writeErr = err
						cancel()
					}
					break
				}
				written += int64(len(data))
				delete(pending, next)
				next++
				if progress != nil {
					progress(written, 0)
				}
			}
		}
		if writeErr == nil && next < len(media.Segments) {
			writeErr = fmt.Errorf("only %d of %d segments arrived", next, len(media.Segments))
		}
		if cerr := f.Close(); cerr != nil && writeErr == nil {
			writeErr = cerr
		}
		writeDone <- writeErr
	}()

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := range jobs {
				seg := media.Segments[i]
				var data []byte
				var err error
				if ctx.Err() != nil {
					err = ctx.Err()
				} else if seg.Offset >= 0 && seg.Length > 0 {
					data, err = d.fetchRange(ctx, client, resolve(base, seg.URI), seg.Offset, seg.Length)
				} else {
					data, err = download.Fetch(ctx, client, resolve(base, seg.URI))
				}
				if err == nil && seg.Key != nil {
					data, err = decryptSegment(seg, data, fetchKey)
				}
				results <- result{index: i, data: data, err: err}
			}
		}()
	}
	for i := range media.Segments {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	close(results)

	if err := <-writeDone; err != nil {
		return err
	}
	return os.Rename(partPath, outPath)
}

// resolvePlaylist fetches the URL and, if it is a master playlist, picks
// the best variant under the cap. The cap only applies to masters: a
// direct media playlist URL was already chosen by whoever linked it.
func (d *Downloader) resolvePlaylist(ctx context.Context, client *http.Client, playlistURL string, cap int) (string, *MediaPlaylist, error) {
	data, err := download.Fetch(ctx, client, playlistURL)
	if err != nil {
		return "", nil, err
	}
	if !IsMaster(data) {
		mp, err := ParseMedia(data)
		return playlistURL, mp, err
	}
	master, err := ParseMaster(data)
	if err != nil {
		return "", nil, err
	}
	if len(master.Variants) == 0 {
		return "", nil, fmt.Errorf("master playlist %s has no variants", playlistURL)
	}
	base, err := url.Parse(playlistURL)
	if err != nil {
		return "", nil, err
	}
	best := -1
	for i, v := range master.Variants {
		if cap > 0 && v.Height > cap {
			continue
		}
		if best == -1 || v.Bandwidth > master.Variants[best].Bandwidth {
			best = i
		}
	}
	if best == -1 {
		// every variant is over the cap: take the shortest offender
		// rather than nothing — a cap is a preference, not a contract
		for i, v := range master.Variants {
			if best == -1 || v.Height < master.Variants[best].Height {
				best = i
			}
		}
	}
	chosen := resolve(base, master.Variants[best].URI)
	data, err = download.Fetch(ctx, client, chosen)
	if err != nil {
		return "", nil, err
	}
	mp, err := ParseMedia(data)
	return chosen, mp, err
}

// fetchRange downloads a byte range of a resource. Some CDNs ignore Range
// and return the whole body; that is handled by slicing locally instead
// of trusting status codes.
func (d *Downloader) fetchRange(ctx context.Context, client *http.Client, target string, offset, length int64) ([]byte, error) {
	data, err := download.Fetch(ctx, client, target)
	if err != nil {
		return nil, err
	}
	if offset+length > int64(len(data)) {
		return nil, fmt.Errorf("segment %s: byte range beyond body size", target)
	}
	return data[offset : offset+length], nil
}

// decryptSegment applies AES-128-CBC per the HLS spec: the IV is the
// explicit one from the playlist, or the segment media sequence number
// as a 128-bit big-endian integer. Keys are the raw bytes of the key
// resource and segments are block aligned.
func decryptSegment(seg Segment, data []byte, fetchKey func(string) ([]byte, error)) ([]byte, error) {
	key, err := fetchKey(seg.Key.URI)
	if err != nil {
		return nil, fmt.Errorf("fetching HLS key: %w", err)
	}
	if len(key) != 16 {
		return nil, fmt.Errorf("HLS key must be 16 bytes for AES-128, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("segment %s is not block aligned (%d bytes) — cannot decrypt", seg.URI, len(data))
	}
	iv := seg.Key.IV
	if iv == nil {
		iv = make([]byte, 16)
		binary.BigEndian.PutUint64(iv[8:], uint64(seg.Seq))
	}
	mode := cipher.NewCBCDecrypter(block, iv)
	mode.CryptBlocks(data, data)
	return data, nil
}

func resolve(base *url.URL, ref string) string {
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return base.ResolveReference(r).String()
}
