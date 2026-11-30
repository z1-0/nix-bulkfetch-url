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
	Timeout  int
	FailFast bool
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

	for slotIdx := range display.workers {
		wg.Add(1)
		go func(slot int) {
			ws := display.workers[slot]
			defer wg.Done()
			defer display.markExited(slot)
			for idx := range ch {
				select {
				case <-ctx.Done():
					continue
				default:
				}

				ws.start(urls[idx])
				result := processURL(ctx, urls[idx], idx, opts, ws)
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

func processURL(ctx context.Context, url string, index int, opts Options, ws *workerState) Result {
	var lastErr error

	for attempt := 1; attempt <= defaultTries; attempt++ {
		if ctx.Err() != nil {
			return Result{Index: index, URL: url, Error: ctx.Err()}
		}

		ws.clearRetry()
		result, err := tryFetch(ctx, url, opts, ws)
		if err == nil {
			return Result{Index: index, URL: url, Hash: result}
		}
		lastErr = err

		var fe *fetchError
		if !errors.As(err, &fe) || !fe.class.retryable() || attempt == defaultTries {
			break
		}

		delay := retryDelay(attempt, fe.status == http.StatusTooManyRequests || fe.status == http.StatusServiceUnavailable, fe.retryAfter)
		ws.retrying(delay, attempt, defaultTries)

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

func tryFetch(ctx context.Context, url string, opts Options, ws *workerState) (string, error) {
	tmpDir, err := os.MkdirTemp("", "nix-bulkfetch-*")
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	dlCtx, cancel := context.WithTimeout(ctx, time.Duration(opts.Timeout)*time.Second)
	defer cancel()

	onProgress := func(downloaded, total int64) {
		ws.update(downloaded, total)
	}

	archivePath := filepath.Join(tmpDir, "download")
	if err := download(dlCtx, url, archivePath, onProgress); err != nil {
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
