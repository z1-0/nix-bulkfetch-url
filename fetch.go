package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type errorClass int

const (
	classTransient errorClass = iota
	classNotFound
	classUnauthorized
	classForbidden
	classMisc
)

func (c errorClass) retryable() bool {
	return c == classTransient
}

type fetchError struct {
	class      errorClass
	status     int
	retryAfter time.Duration

	written   int64
	resumable bool
	err       error
}

func (e *fetchError) Error() string {
	if e.status != 0 {

		if e.err != nil {
			return fmt.Sprintf("HTTP error %d (curl error: %v)", e.status, e.err)
		}
		return fmt.Sprintf("HTTP error %d", e.status)
	}
	if e.err != nil {
		return e.err.Error()
	}
	return "transfer failed"
}

func (e *fetchError) Unwrap() error {
	return e.err
}

func successfulStatus(code int) bool {
	switch code {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent, http.StatusPartialContent, http.StatusNotModified, 0:
		return true
	}
	return false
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

	if code >= 400 && code < 500 {
		return classMisc
	}
	return classTransient
}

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

func clampedExponential(base time.Duration, attempt int, ceil time.Duration) time.Duration {
	shift := attempt - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 31 {
		shift = 31
	}
	v := base << uint(shift)
	if v > ceil || v < 0 {
		return ceil
	}
	return v
}

func retryDelay(cfg NixConfig, attempt int, rateLimited bool, retryAfter time.Duration) time.Duration {
	base := cfg.RetryDelay
	if rateLimited {
		base = cfg.RetryDelayRateLimited
	}
	backoff := clampedExponential(base, attempt, cfg.RetryMaxDelay)

	floor := retryAfter
	if floor < 0 {
		floor = 0
	}

	if !cfg.RetryJitter {
		if backoff > floor {
			return backoff
		}
		return floor
	}

	ceiling := floor + backoff
	if ceiling <= floor {
		return floor
	}
	return floor + time.Duration(rand.Int64N(int64(ceiling-floor)+1))
}

type contentRange struct {
	start       int64
	unsatisfied bool
}

func parseContentRange(v string) contentRange {
	i := 0
	for i < len(v) && (v[i] < '0' || v[i] > '9') && v[i] != '*' {
		i++
	}
	if i >= len(v) {
		return contentRange{start: -1}
	}
	if v[i] == '*' {
		return contentRange{start: -1, unsatisfied: true}
	}
	var n int64
	for ; i < len(v) && v[i] >= '0' && v[i] <= '9'; i++ {
		n = n*10 + int64(v[i]-'0')
	}
	return contentRange{start: n}
}

func newHTTPClient(cfg NixConfig) (*http.Client, error) {
	dialer := &net.Dialer{
		Timeout:   cfg.ConnectTimeout,
		KeepAlive: 30 * time.Second,
	}

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   cfg.ConnectTimeout,
		ForceAttemptHTTP2:     cfg.HTTP2,
		ExpectContinueTimeout: time.Second,
	}

	if cfg.SSLCertFile != "" {
		pem, err := os.ReadFile(cfg.SSLCertFile)
		if err != nil {
			return nil, fmt.Errorf("reading ssl-cert-file %s: %w", cfg.SSLCertFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates found in ssl-cert-file %s", cfg.SSLCertFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	}

	return &http.Client{Transport: &netrcTransport{
		next: &limitedTransport{next: transport, slots: make(chan struct{}, max(cfg.HTTPConnections, 0))},
		path: cfg.NetrcFile,
	}}, nil
}

type netrcTransport struct {
	next http.RoundTripper
	path string
}

func (t *netrcTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.path != "" && req.Header.Get("Authorization") == "" {
		if user, pass, ok := netrcCredentials(t.path, req.URL); ok {

			req = req.Clone(req.Context())
			req.SetBasicAuth(user, pass)
		}
	}
	return t.next.RoundTrip(req)
}

type limitedTransport struct {
	next  http.RoundTripper
	slots chan struct{}
}

func (t *limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if cap(t.slots) == 0 {
		return t.next.RoundTrip(req)
	}
	select {
	case t.slots <- struct{}{}:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}

	resp, err := t.next.RoundTrip(req)
	if err != nil {
		<-t.slots
		return nil, err
	}
	resp.Body = &releaseBody{ReadCloser: resp.Body, release: func() { <-t.slots }}
	return resp, nil
}

type releaseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releaseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}

func downloadFile(u *url.URL, dest string, onProgress progressFunc) error {
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return &fetchError{
			class: classMisc,
			err:   errors.New("URL using bad/illegal format or missing URL (3) URL rejected: Bad file:// URL"),
		}
	}
	if u.Path == "" || !filepath.IsAbs(u.Path) {
		return &fetchError{
			class: classMisc,
			err:   errors.New("URL using bad/illegal format or missing URL (3) URL rejected: Bad file:// URL"),
		}
	}

	path := u.Path

	if decoded, err := url.PathUnescape(path); err == nil {
		path = decoded
	}

	notFound := func() error {
		return &fetchError{
			class: classNotFound,
			err:   fmt.Errorf("Could not read a file:// file (37) Could not open file %s", path),
		}
	}

	f, err := os.Open(path)
	if err != nil {
		return notFound()
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return notFound()
	}

	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return &fetchError{class: classMisc, err: fmt.Errorf("creating file: %w", err)}
	}
	defer out.Close()

	if fi.IsDir() {

		names, err := f.Readdirnames(-1)
		if err != nil {
			return notFound()
		}
		var written int64
		for _, name := range names {
			if strings.HasPrefix(name, ".") {
				continue
			}
			line := name + "\n"
			n, err := out.WriteString(line)
			written += int64(n)
			if onProgress != nil {
				onProgress(written, 0)
			}
			if err != nil {
				return &fetchError{class: classMisc, err: fmt.Errorf("writing file: %w", err)}
			}
		}
		return nil
	}

	total := fi.Size()
	if onProgress != nil {
		onProgress(0, total)
	}
	written, err := io.Copy(out, &progressReader{
		r:          f,
		onProgress: onProgress,
		total:      total,
	})
	if err != nil {
		return &fetchError{class: classMisc, written: written, err: fmt.Errorf("writing file: %w", err)}
	}
	return nil
}

func download(ctx context.Context, client *http.Client, cfg NixConfig, rawURL, dest string, onProgress progressFunc) error {

	if u, err := url.Parse(rawURL); err == nil && u.Scheme == "file" {
		return downloadFile(u, dest, onProgress)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var start int64
	if fi, statErr := os.Stat(dest); statErr == nil && fi.Size() > 0 {
		start = fi.Size()
	}

	guard := newStallGuard(cfg.StalledDownloadTimeout, cancel)
	defer guard.stop()

	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return &fetchError{class: classMisc, err: fmt.Errorf("creating request: %w", err)}
	}

	req.Header.Set("User-Agent", userAgent(cfg))

	if start > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	} else {
		req.Header.Set("Accept-Encoding", "deflate, gzip")
	}

	resp, err := client.Do(req)
	if err != nil {
		if guard.stalled() {
			return &fetchError{
				class:   classTransient,
				written: start,
				err:     stallError(cfg.StalledDownloadTimeout),
			}
		}
		return &fetchError{class: classifyTransport(err), written: start, err: err}
	}
	defer resp.Body.Close()

	if !successfulStatus(resp.StatusCode) {
		return &fetchError{
			class:      classifyStatus(resp.StatusCode),
			status:     resp.StatusCode,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			written:    start,
		}
	}

	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	hasEncoding := encoding != "" && encoding != "identity"
	resumable := strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes") && !hasEncoding

	if start > 0 {
		cr := parseContentRange(resp.Header.Get("Content-Range"))
		switch {
		case cr.unsatisfied:

		case cr.start == start:

		case resp.ContentLength == start:

			return nil
		default:
			return &fetchError{
				class:     classTransient,
				status:    resp.StatusCode,
				written:   start,
				resumable: resumable,
				err:       errors.New("Requested range was not delivered by the server"),
			}
		}
	}

	total := resp.ContentLength
	if total < 0 {
		total = 0
	} else {
		total += start
	}
	if onProgress != nil {
		onProgress(start, total)
	}

	flags := os.O_WRONLY | os.O_CREATE
	if start > 0 {
		flags |= os.O_APPEND
	}
	f, err := os.OpenFile(dest, flags, 0644)
	if err != nil {
		return &fetchError{class: classMisc, written: start, err: fmt.Errorf("creating file: %w", err)}
	}
	defer f.Close()

	wire := newThrottleReader(ctx, &guardReader{r: resp.Body, guard: guard}, cfg.DownloadSpeed, guard)
	counted := &progressReader{
		r:          wire,
		onProgress: onProgress,
		base:       start,
		total:      total,
	}

	body, ferr := decodeBody(counted, encoding, func() bool {

		return counted.readErr == nil
	})
	if ferr != nil {

		if guard.stalled() {
			return &fetchError{class: classTransient, written: start, err: stallError(cfg.StalledDownloadTimeout)}
		}
		ferr.written = start + counted.downloaded
		ferr.resumable = resumable
		return ferr
	}

	if _, err = io.Copy(f, body); err != nil {
		written := start + counted.downloaded
		if guard.stalled() {
			return &fetchError{class: classTransient, written: written, resumable: resumable, err: stallError(cfg.StalledDownloadTimeout)}
		}

		if isTruncatedStream(err) && counted.readErr == nil {
			return nil
		}

		class := classMisc
		if counted.readErr != nil && !isDecompressionError(counted.readErr) {
			class = classTransient
		}
		return &fetchError{class: class, written: written, resumable: resumable, err: fmt.Errorf("writing file: %w", err)}
	}

	return nil
}

func stallError(limit time.Duration) error {
	return fmt.Errorf("Timeout was reached (28) Operation too slow. Less than 1 bytes/sec transferred the last %d seconds", int64(limit/time.Second))
}
