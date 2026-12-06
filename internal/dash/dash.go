package dash

// dash.go: the download engine. Segment addressing is solved by the MPD
// package; this file solves fetching — concurrent workers, one ordered
// writer, one .part file, one rename at the end. Same posture as the HLS
// engine, kept separate because the two manifests fail in different ways
// and the error messages should say which world broke.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/w87x/ydl/internal/download"
)

// Downloader fetches one DASH representation into a single output file.
type Downloader struct {
	Client  *http.Client
	Workers int
}

// Download resolves mpdURL, locates representationID, and writes the
// initialization segment followed by every media segment, in order,
// into outPath.
func (d *Downloader) Download(ctx context.Context, mpdURL, representationID, outPath string, progress download.Progress) error {
	client := d.Client
	if client == nil {
		client = http.DefaultClient
	}
	workers := d.Workers
	if workers < 1 {
		workers = 4
	}

	data, err := download.Fetch(ctx, client, mpdURL)
	if err != nil {
		return err
	}
	mpd, err := ParseMPD(data)
	if err != nil {
		return err
	}
	if strings.EqualFold(mpd.Type, "dynamic") {
		return fmt.Errorf("%s is a dynamic (live) MPD — live capture is not supported yet, and ydl refuses to download forever", mpdURL)
	}

	rep, _, ok := mpd.FindRepresentation(representationID)
	if !ok {
		return fmt.Errorf("representation %s not found in %s", representationID, mpdURL)
	}

	presentationSec, _ := mpd.DurationSeconds()
	segs, err := SegmentURLs(rep, presentationSec)
	if err != nil {
		return err
	}

	base, err := url.Parse(mpdURL)
	if err != nil {
		return err
	}
	if rep.BaseURL != "" {
		if rb, err := url.Parse(rep.BaseURL); err == nil {
			base = base.ResolveReference(rb)
		}
	}
	for i := range segs {
		segs[i].URL = resolve(base, segs[i].URL)
	}

	// estimated total from bandwidth times duration — honest enough for
	// an ETA, flagged by the estimate in the progress contract
	var total int64
	if presentationSec > 0 && rep.Bandwidth > 0 {
		total = int64(float64(rep.Bandwidth) * presentationSec / 8)
	}

	partPath := outPath + ".part"
	f, err := os.Create(partPath)
	if err != nil {
		return err
	}
	defer os.Remove(partPath) // a no-op on success; the rename moves the name away

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		index int
		data  []byte
		err   error
	}
	jobs := make(chan int)
	results := make(chan result, workers)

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
					progress(written, total)
				}
			}
		}
		if writeErr == nil && next < len(segs) {
			writeErr = fmt.Errorf("only %d of %d segments arrived", next, len(segs))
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
				data, err := download.Fetch(ctx, client, segs[i].URL)
				if err == nil && ctx.Err() != nil {
					err = ctx.Err()
				}
				results <- result{index: i, data: data, err: err}
			}
		}()
	}
	for i := range segs {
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

func resolve(base *url.URL, ref string) string {
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return base.ResolveReference(r).String()
}
