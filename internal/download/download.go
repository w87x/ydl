// Package download is the plain HTTP engine: one URL to one file, with
// Range resume and bounded retries. Every fancier engine (HLS, DASH)
// borrows the same posture — .part file, rename on completion, retry
// with backoff, honest errors.
package download

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// userAgent identifies ydl honestly. Some CDNs reject empty agents, and
// pretending to be a browser would be a lie.
const userAgent = "ydl/0.1 (+https://github.com/w87x/ydl)"

// Progress reports cumulative bytes. total is 0 when the size is
// unknown; the UI is expected to handle that case rather than guess.
type Progress func(done, total int64)

// maxAttempts bounds retries. Three tries with growing pauses covers
// transient CDN hiccups without turning a dead URL into a slow one.
const maxAttempts = 3

// Download streams url into outPath, resuming a leftover .part file when
// the server honors Range, and renaming the .part file into place only
// after the last byte lands.
func Download(ctx context.Context, client *http.Client, url, outPath string, progress Progress) error {
	if client == nil {
		client = http.DefaultClient
	}
	partPath := outPath + ".part"

	// a partial file from an interrupted run is free progress — keep it
	var offset int64
	if st, err := os.Stat(partPath); err == nil {
		offset = st.Size()
	}

	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	var done int64
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			// linear backoff: enough to let a flaky edge recover,
			// small enough that a failing test run stays fast
			select {
			case <-time.After(time.Duration(attempt-1) * 150 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", userAgent)
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}

		resp, err := client.Do(req)
		if err != nil {
			if attempt == maxAttempts {
				return fmt.Errorf("fetch %s: %w", url, err)
			}
			continue
		}

		switch {
		case resp.StatusCode == http.StatusPartialContent:
			// resumed: the server is sending the tail
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				resp.Body.Close()
				return err
			}
			done = offset
		case resp.StatusCode == http.StatusOK && offset > 0:
			// the server ignored Range — the .part bytes are useless
			resp.Body.Close()
			if err := f.Truncate(0); err != nil {
				return err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			offset = 0
			done = 0
			continue
		case resp.StatusCode == http.StatusOK:
			done = 0
		default:
			resp.Body.Close()
			if attempt == maxAttempts || resp.StatusCode < 500 {
				return fmt.Errorf("fetch %s: unexpected status %s", url, resp.Status)
			}
			continue
		}

		total := resp.ContentLength
		if total > 0 {
			// ContentLength is the remaining length when resuming
			total += done
		}
		if progress != nil {
			progress(done, total)
		}

		n, err := io.Copy(f, &progressReader{r: resp.Body, progress: progress, done: done, total: total})
		resp.Body.Close()
		done += n
		if err != nil {
			if attempt == maxAttempts {
				return fmt.Errorf("download %s: %w", url, err)
			}
			// a partial body still counts — resume from where it stopped
			offset = done
			continue
		}

		if err := f.Close(); err != nil {
			return err
		}
		if err := os.Rename(partPath, outPath); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("fetch %s: exhausted retries", url)
}

// progressReader forwards a throttled progress signal. Reporting on every
// Read would flood the UI; reporting on a clock keeps the line live
// without burning CPU.
type progressReader struct {
	r        io.Reader
	progress Progress
	done     int64
	total    int64
	last     time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if p.progress != nil && (time.Since(p.last) > 100*time.Millisecond || err == io.EOF) {
		p.last = time.Now()
		p.progress(p.done, p.total)
	}
	return n, err
}

// Fetch retrieves a whole URL into memory with the same retry posture as
// Download. It exists for manifests and keys and segments — small
// payloads where buffering is cheaper than streaming machinery.
func Fetch(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-time.After(time.Duration(attempt-1) * 150 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("fetch %s: status %s", url, resp.Status)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("fetch %s: unexpected status %s", url, resp.Status)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		return data, nil
	}
	return nil, lastErr
}
