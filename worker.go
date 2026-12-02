package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Options struct {
	Workers  int
	HashType string
	Format   string
	Unpack   bool
	FailFast bool
	Nix      NixConfig
}

type Result struct {
	Index int
	URL   string
	Hash  string
	Error error
}

func WorkerPool(urls []string, opts Options) []Result {
	results := make([]Result, len(urls))
	ch := make(chan int, len(urls))
	var wg sync.WaitGroup
	var mu sync.Mutex

	total := len(urls)

	display := newProgressDisplay(opts.Workers, total)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	display.start(ctx)

	client, clientErr := newHTTPClient(opts.Nix)

	for slotIdx := range display.workers {
		wg.Add(1)
		go func(slot int) {
			ws := display.workers[slot]
			defer wg.Done()
			defer display.markExited(slot)
			for idx := range ch {

				select {
				case <-ctx.Done():
					mu.Lock()
					results[idx] = Result{Index: idx, URL: urls[idx], Error: ctx.Err()}
					mu.Unlock()
					continue
				default:
				}

				ws.start(urls[idx])
				var result Result
				if clientErr != nil {
					result = Result{Index: idx, URL: urls[idx], Error: clientErr}
					ws.fail(clientErr.Error())
				} else {
					result = processURL(ctx, client, urls[idx], idx, opts, ws)
				}
				display.completed.Add(1)

				mu.Lock()
				results[idx] = result
				if opts.FailFast && result.Error != nil {
					cancel()
				}
				mu.Unlock()
			}
		}(slotIdx)
	}

	for i := range urls {
		ch <- i
	}
	close(ch)

	wg.Wait()
	display.stop()
	return results
}

func processURL(ctx context.Context, client *http.Client, url string, index int, opts Options, ws *workerState) Result {
	var lastErr error

	tries := opts.Nix.Tries
	if tries < 1 {

		tries = 1
	}

	tmpDir, err := os.MkdirTemp("", "nix-bulkfetch-*")
	if err != nil {
		lastErr = fmt.Errorf("creating temp dir: %w", err)
		ws.fail(lastErr.Error())
		return Result{Index: index, URL: url, Error: lastErr}
	}
	defer os.RemoveAll(tmpDir)

	for attempt := 1; attempt <= tries; attempt++ {
		if ctx.Err() != nil {
			return Result{Index: index, URL: url, Error: ctx.Err()}
		}

		ws.clearRetry()
		result, err := tryFetch(ctx, client, url, tmpDir, opts, ws)
		if err == nil {
			return Result{Index: index, URL: url, Hash: result}
		}
		lastErr = err

		var fe *fetchError
		if !errors.As(err, &fe) || !shouldRetry(fe, attempt, tries) {
			break
		}

		delay := retryDelay(opts.Nix, attempt, fe.status == http.StatusTooManyRequests || fe.status == http.StatusServiceUnavailable, fe.retryAfter)
		ws.retrying(delay, attempt, tries)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Result{Index: index, URL: url, Error: ctx.Err()}
		case <-timer.C:
		}
	}

	ws.fail(lastErr.Error())
	return Result{Index: index, URL: url, Error: lastErr}
}

func shouldRetry(fe *fetchError, attempt, tries int) bool {
	if !fe.class.retryable() || attempt >= tries {
		return false
	}
	if fe.written != 0 && !fe.resumable {
		return false
	}
	return true
}

func tryFetch(ctx context.Context, client *http.Client, url, tmpDir string, opts Options, ws *workerState) (string, error) {
	onProgress := func(downloaded, total int64) {
		ws.update(downloaded, total)
	}

	archivePath := filepath.Join(tmpDir, "download")
	if err := download(ctx, client, opts.Nix, url, archivePath, onProgress); err != nil {
		return "", fmt.Errorf("downloading: %w", err)
	}

	hashPath := archivePath

	if opts.Unpack {
		unpackDir := filepath.Join(tmpDir, "unpacked")
		if err := unpackWithSource(archivePath, unpackDir, url); err != nil {
			return "", fmt.Errorf("unpacking: %w", err)
		}
		root, err := archiveRoot(unpackDir, url)
		if err != nil {
			return "", fmt.Errorf("unpacking: %w", err)
		}
		hashPath = root
	}

	hash, err := nixHash(opts.HashType, opts.Format, hashPath, !opts.Unpack)
	if err != nil {
		return "", fmt.Errorf("hashing: %w", err)
	}

	return hash, nil
}
