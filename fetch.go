package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

var client = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	},
}

// Retry policy, mirroring Nix's file-transfer settings so a run behaves like
// nix-prefetch-url.
const (
	// defaultTries is the total number of attempts, not the number of retries.
	// Nix's filetransfer-retry-attempts is defined the same way: a value of 5
	// means one initial request plus four retries. Naming it after Nix's
	// setting keeps the two easy to compare.
	defaultTries            = 5     // filetransfer-retry-attempts
	retryDelayMs            = 100   // filetransfer-retry-delay
	retryDelayRateLimitedMs = 5000  // filetransfer-retry-delay-rate-limited
	retryMaxDelayMs         = 60000 // filetransfer-retry-max-delay
)

// errorClass decides whether a failed transfer is worth retrying. Mirrors
// Nix's TransferItem::classifyError.
type errorClass int

const (
	classTransient    errorClass = iota // connection errors, 408, 429, most 5xx
	classNotFound                       // 404, 410
	classUnauthorized                   // 401, 407
	classForbidden                      // 403
	classMisc                           // other 4xx, unsupported protocol, redirect loop
)

func (c errorClass) retryable() bool {
	return c == classTransient
}

type fetchError struct {
	class      errorClass
	status     int
	retryAfter time.Duration
	err        error
}

func (e *fetchError) Error() string {
	if e.status != 0 {
		return fmt.Sprintf("HTTP %d", e.status)
	}
	return e.err.Error()
}

func (e *fetchError) Unwrap() error {
	return e.err
}

func classifyStatus(code int) errorClass {
	switch code {
	case http.StatusUnauthorized, http.StatusProxyAuthRequired:
		return classUnauthorized
	case http.StatusForbidden:
		return classForbidden
	case http.StatusNotFound, http.StatusGone:
		return classNotFound
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return classTransient
	case http.StatusNotImplemented, http.StatusHTTPVersionNotSupported, 511:
		return classMisc
	}
	// Other 4xx are client errors and not worth retrying. Everything else,
	// most 5xx included, is transient.
	if code >= 400 && code < 500 {
		return classMisc
	}
	return classTransient
}

// classifyTransport maps a connection-level failure onto Nix's classification:
// unrecoverable configuration errors are Misc, everything else is Transient.
func classifyTransport(err error) errorClass {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		msg := uerr.Err.Error()
		if strings.Contains(msg, "unsupported protocol scheme") ||
			(strings.Contains(msg, "stopped after") && strings.Contains(msg, "redirects")) {
			return classMisc
		}
	}
	return classTransient
}

// parseRetryAfter reads RFC 7231 §7.1.3: either delay-seconds or an HTTP-date.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// clampedExponential mirrors Nix's clampedExponential: base << (attempt-1),
// capped at ceil. attempt is 1-based (1 = first retry).
func clampedExponential(base int64, attempt int, ceil int64) int64 {
	shift := attempt - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 31 {
		shift = 31
	}
	v := uint64(base) << uint(shift)
	if v > uint64(ceil) {
		return ceil
	}
	return int64(v)
}

// retryDelay mirrors Nix's computeRetryDelayMs. Retry-After is a hard floor:
// the server asked for at least that long. With jitter, the delay is drawn
// uniformly from [floor, floor+backoff] so concurrent clients do not retry in
// lockstep.
func retryDelay(attempt int, rateLimited bool, retryAfter time.Duration) time.Duration {
	base := int64(retryDelayMs)
	if rateLimited {
		base = retryDelayRateLimitedMs
	}
	backoff := clampedExponential(base, attempt, retryMaxDelayMs)

	floor := retryAfter.Milliseconds()
	if floor < 0 {
		floor = 0
	}

	ceiling := floor + backoff
	if ceiling <= floor {
		return time.Duration(floor) * time.Millisecond
	}
	return time.Duration(floor+rand.Int64N(ceiling-floor+1)) * time.Millisecond
}

func download(ctx context.Context, url, dest string, onProgress progressFunc) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return &fetchError{class: classMisc, err: fmt.Errorf("creating request: %w", err)}
	}

	resp, err := client.Do(req)
	if err != nil {
		return &fetchError{class: classifyTransport(err), err: fmt.Errorf("downloading: %w", err)}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return &fetchError{
			class:      classifyStatus(resp.StatusCode),
			status:     resp.StatusCode,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	total := resp.ContentLength
	if total < 0 {
		total = 0
	}
	if onProgress != nil {
		onProgress(0, total)
	}

	f, err := os.Create(dest)
	if err != nil {
		return &fetchError{class: classMisc, err: fmt.Errorf("creating file: %w", err)}
	}
	defer f.Close()

	pr := &progressReader{
		r:          resp.Body,
		onProgress: onProgress,
		total:      total,
	}

	if _, err = io.Copy(f, pr); err != nil {
		return &fetchError{class: classTransient, err: fmt.Errorf("writing file: %w", err)}
	}

	return nil
}
