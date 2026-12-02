package main

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseNetrcMatchesCurl(t *testing.T) {
	tests := []struct {
		name     string
		contents string
		host     string
		login    string
		pass     string
		ok       bool
	}{

		{"hash inside value", "machine h login a password p#ss\n", "h", "a", "p#ss", true},
		{"trailing comment", "machine h login a password b # note\n", "h", "a", "b", true},
		{"leading comment", "# note\nmachine h login a password b\n", "h", "a", "b", true},
		{"quoted value with space", `machine h login a password "p ss"` + "\n", "h", "a", "p ss", true},
		{"quoted value with hash", `machine h login a password "p#q"` + "\n", "h", "a", "p#q", true},

		{"bare machine", "machine h\n", "h", "", "", false},
		{"login without password", "machine h login a\n", "h", "a", "", true},
		{"password without login", "machine h password b\n", "h", "", "b", true},
		{"first matching block wins", "machine h login first password 1\nmachine h login second password 2\n", "h", "first", "1", true},
		{"default applies to any host", "default login d password dp\n", "anything", "d", "dp", true},

		{"keywords are case-insensitive", "MACHINE h LOGIN a PASSWORD b\n", "h", "a", "b", true},
		{"mixed case keywords", "MaChInE h LoGiN a PaSsWoRd b\n", "h", "a", "b", true},
		{"host match is case-insensitive", "machine LOCALHOST login a password b\n", "localhost", "a", "b", true},
		{"inline hash does not start a comment", "machine h login a # password b\n", "h", "a", "b", true},
		{"indented comment is a comment", "   # note\nmachine h login a password b\n", "h", "a", "b", true},
		{"quoted tab escape", `machine h login a password "p\tq"` + "\n", "h", "a", "p\tq", true},
		{"quoted newline escape", `machine h login a password "p\nq"` + "\n", "h", "a", "p\nq", true},
		{"quoted backslash escape", `machine h login a password "p\\q"` + "\n", "h", "a", `p\q`, true},
		{"quoted escaped quote", `machine h login a password "p\"q"` + "\n", "h", "a", `p"q`, true},
		{"quoted machine name", "machine \"h\" login a password b\n", "h", "a", "b", true},
		{"empty quoted login and password", "machine h login \"\" password \"\"\n", "h", "", "", false},
		{"machine named after a keyword", "machine machine login u password p\n", "machine", "u", "p", true},
		{"machine named default", "machine default login a password b\n", "default", "a", "b", true},
		{"account is ignored", "machine h login a account acct password b\n", "h", "a", "b", true},
		{"account value that spells a keyword", "machine h login a account login password b\n", "h", "a", "b", true},
		{"tab separated", "machine\th\tlogin\ta\tpassword\tb\n", "h", "a", "b", true},
		{"junk words are skipped", "junk words here machine h login a password b\n", "h", "a", "b", true},

		{"macdef ends the entry", "machine h login a password b macdef m\n\nlogin evil password evilpw\n", "h", "a", "b", true},
		{"macdef body is skipped", "macdef m\nmachine h login evil password evilpw\n\nmachine h login a password b\n", "h", "a", "b", true},
		{"macdef body without a blank line runs to eof", "macdef m\nmachine h login evil password evilpw\nmachine h login a password b\n", "h", "", "", false},
		{"macdef ends at a spaces-only line", "macdef m\nmachine h login evil password evilpw\n   \nmachine h login a password b\n", "h", "a", "b", true},
		{"macdef ends at a tab-only line", "macdef m\nmachine h login evil password evilpw\n\t\nmachine h login a password b\n", "h", "a", "b", true},
		{"macdef ends at a crlf blank line", "macdef m\nmachine h login evil password evilpw\r\n\r\nmachine h login a password b\r\n", "h", "a", "b", true},
		{"macdef swallows a trailing entry", "macdef m\nmachine h login evil password evilpw\n", "h", "", "", false},

		{"empty login stops the scan", "machine h login \"\"\nmachine h login b password c\n", "h", "", "", false},
		{"empty password stops the scan", "machine h login a password \"\"\nmachine h login b password c\n", "h", "a", "", true},
		{"default with empty credentials stops the scan", "default login \"\" password \"\"\nmachine h login a password b\n", "h", "", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			login, pass, ok := parseNetrc(tt.contents, tt.host)
			if ok != tt.ok || login != tt.login || pass != tt.pass {
				t.Fatalf("got %q/%q ok=%v, want %q/%q ok=%v", login, pass, ok, tt.login, tt.pass, tt.ok)
			}
		})
	}
}

func TestNetrcCredentialsMissingFile(t *testing.T) {
	u, err := url.Parse("https://example.org/x")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := netrcCredentials("/nonexistent/netrc", u); ok {
		t.Fatal("a missing netrc file must mean no credentials")
	}
}

func TestDecodeBodyTruncatedStreams(t *testing.T) {
	raw := bytes.Repeat([]byte("hello world\n"), 100)

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	fullGzip := gz.Bytes()

	var zl bytes.Buffer
	zlw := zlib.NewWriter(&zl)
	if _, err := zlw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zlw.Close(); err != nil {
		t.Fatal(err)
	}
	fullZlib := zl.Bytes()

	transportOK := func() bool { return true }
	transportBroken := func() bool { return false }

	t.Run("empty gzip body decodes to nothing", func(t *testing.T) {
		r, ferr := decodeBody(strings.NewReader(""), "gzip", transportOK)
		if ferr != nil {
			t.Fatalf("unexpected error: %v", ferr)
		}
		out, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 0 {
			t.Fatalf("got %d bytes, want 0", len(out))
		}
	})

	t.Run("short gzip payload with a clean transport is empty", func(t *testing.T) {
		r, ferr := decodeBody(strings.NewReader("x"), "gzip", transportOK)
		if ferr != nil {
			t.Fatalf("unexpected error: %v", ferr)
		}
		out, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 0 {
			t.Fatalf("got %d bytes, want 0", len(out))
		}
	})

	t.Run("short gzip payload on a broken transport is an error", func(t *testing.T) {
		if _, ferr := decodeBody(strings.NewReader("x"), "gzip", transportBroken); ferr == nil {
			t.Fatal("expected a read error to surface")
		}
	})

	t.Run("garbage gzip header is permanent", func(t *testing.T) {
		_, ferr := decodeBody(strings.NewReader("garbagegarbage"), "gzip", transportOK)
		if ferr == nil {
			t.Fatal("expected an error")
		}
		if ferr.class != classMisc {
			t.Fatalf("class = %v, want classMisc (CURLE_BAD_CONTENT_ENCODING)", ferr.class)
		}
	})

	t.Run("truncated gzip stream yields the decoded prefix", func(t *testing.T) {
		r, ferr := decodeBody(bytes.NewReader(fullGzip[:len(fullGzip)/2]), "gzip", transportOK)
		if ferr != nil {
			t.Fatalf("unexpected error: %v", ferr)
		}
		out, err := io.ReadAll(r)
		if err == nil {
			t.Fatal("expected the decoder to report a truncated stream")
		}
		if !isTruncatedStream(err) {
			t.Fatalf("err = %v, want a truncated-stream error", err)
		}
		if len(out) == 0 || len(out) >= len(raw) {
			t.Fatalf("got %d decoded bytes, want a non-empty prefix of %d", len(out), len(raw))
		}
	})

	t.Run("corrupt gzip checksum is permanent", func(t *testing.T) {
		bad := append([]byte(nil), fullGzip...)
		bad[len(bad)-5] ^= 0xff
		r, ferr := decodeBody(bytes.NewReader(bad), "gzip", transportOK)
		if ferr != nil {
			t.Fatalf("header is intact, so setup must succeed: %v", ferr)
		}
		_, err := io.ReadAll(r)
		if !isDecompressionError(err) {
			t.Fatalf("err = %v, want a decompression error", err)
		}
	})

	t.Run("corrupt zlib checksum is permanent", func(t *testing.T) {
		bad := append([]byte(nil), fullZlib...)
		bad[len(bad)-2] ^= 0xff
		r, ferr := decodeBody(bytes.NewReader(bad), "deflate", transportOK)
		if ferr != nil {
			t.Fatalf("header is intact, so setup must succeed: %v", ferr)
		}
		_, err := io.ReadAll(r)
		if !isDecompressionError(err) {
			t.Fatalf("err = %v, want a decompression error (zlib.ErrChecksum)", err)
		}
	})
}

func TestShouldRetryMatchesNix(t *testing.T) {
	tests := []struct {
		name    string
		fe      *fetchError
		attempt int
		tries   int
		want    bool
	}{
		{"transient, attempts left", &fetchError{class: classTransient}, 1, 5, true},
		{"transient, last attempt", &fetchError{class: classTransient}, 5, 5, false},
		{"not found is final", &fetchError{class: classNotFound, status: 404}, 1, 5, false},
		{"forbidden is final", &fetchError{class: classForbidden, status: 403}, 1, 5, false},
		{"misc is final", &fetchError{class: classMisc}, 1, 5, false},
		{"wrote bytes, resumable", &fetchError{class: classTransient, written: 100, resumable: true}, 1, 5, true},
		{"wrote bytes, not resumable", &fetchError{class: classTransient, written: 100, resumable: false}, 1, 5, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldRetry(tt.fe, tt.attempt, tt.tries); got != tt.want {
				t.Fatalf("shouldRetry = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseContentRange(t *testing.T) {
	tests := []struct {
		header      string
		wantStart   int64
		unsatisfied bool
	}{
		{"bytes 100000-199999/200000", 100000, false},
		{"bytes 0-49999/200000", 0, false},

		{"100000-199999/200000", 100000, false},
		{"bytes */200000", -1, true},
		{"", -1, false},
		{"bytes garbage", -1, false},
	}
	for _, tt := range tests {
		got := parseContentRange(tt.header)
		if got.start != tt.wantStart || got.unsatisfied != tt.unsatisfied {
			t.Errorf("parseContentRange(%q) = {%d %v}, want {%d %v}",
				tt.header, got.start, got.unsatisfied, tt.wantStart, tt.unsatisfied)
		}
	}
}

func TestResumeDecision(t *testing.T) {
	const full = "0123456789"
	whole := strings.Repeat(full, 20000)
	firstHalf := whole[:100000]

	tests := []struct {
		name     string
		status   int
		header   map[string]string
		body     string
		wantHash string
		wantErr  string
	}{
		{
			name:     "206 continuing at the offset appends",
			status:   http.StatusPartialContent,
			header:   map[string]string{"Content-Range": "bytes 100000-199999/200000"},
			body:     whole[100000:],
			wantHash: whole,
		},
		{
			name:     "200 with Content-Length equal to offset is already complete",
			status:   http.StatusOK,
			header:   map[string]string{"Content-Length": "100000"},
			body:     "",
			wantHash: firstHalf,
		},
		{
			name:    "206 at the wrong offset is a range error",
			status:  http.StatusPartialContent,
			header:  map[string]string{"Content-Range": "bytes 0-49999/200000"},
			body:    whole[:50000],
			wantErr: "Requested range was not delivered by the server",
		},
		{
			name:    "200 ignoring the range is a range error",
			status:  http.StatusOK,
			header:  map[string]string{"Content-Range": ""},
			body:    whole,
			wantErr: "Requested range was not delivered by the server",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

				if r.Header.Get("Range") == "" {
					w.Header().Set("Accept-Ranges", "bytes")
					w.Header().Set("Content-Length", strconv.Itoa(len(whole)))
					w.WriteHeader(http.StatusOK)
					io.WriteString(w, firstHalf)
					return
				}
				for k, v := range tt.header {
					if v != "" {
						w.Header().Set(k, v)
					}
				}
				if _, ok := tt.header["Content-Length"]; !ok {
					w.Header().Set("Content-Length", strconv.Itoa(len(tt.body)))
				}
				w.Header().Set("Accept-Ranges", "bytes")
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			defer srv.Close()

			dir := t.TempDir()
			dest := filepath.Join(dir, "download")
			client, err := newHTTPClient(NixConfig{HTTPConnections: 1})
			if err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(dest, []byte(firstHalf), 0644); err != nil {
				t.Fatal(err)
			}

			err = download(context.Background(), client, NixConfig{Tries: 1}, srv.URL, dest, nil)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.wantHash {
				t.Fatalf("file is %d bytes, want %d", len(got), len(tt.wantHash))
			}
		})
	}
}

func TestNetrcTransportFollowsRedirectHost(t *testing.T) {

	var secondAuth string
	var secondSrv *httptest.Server
	secondSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondAuth = r.Header.Get("Authorization")
		io.WriteString(w, "ok")
	}))
	defer secondSrv.Close()

	secondURL := strings.Replace(secondSrv.URL, "127.0.0.1", "localhost", 1)

	firstSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, secondURL, http.StatusFound)
	}))
	defer firstSrv.Close()

	dir := t.TempDir()
	netrcPath := filepath.Join(dir, "netrc")
	contents := "machine 127.0.0.1 login first password one\n" +
		"machine localhost login second password two\n"
	if err := os.WriteFile(netrcPath, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}

	client, err := newHTTPClient(NixConfig{HTTPConnections: 1, NetrcFile: netrcPath})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(firstSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("second:two"))
	if secondAuth != want {
		t.Fatalf("redirected request sent %q, want %q", secondAuth, want)
	}
}

func TestDownloadFile(t *testing.T) {
	dir := t.TempDir()

	filePath := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(filePath, []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "out")
	if err := downloadFile(mustURL(t, "file://"+filePath), dest, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello\n" {
		t.Fatalf("got %q, want %q", got, "hello\n")
	}

	listDir := filepath.Join(dir, "listing")
	if err := os.Mkdir(listDir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"zeta", ".hidden", "alpha"} {
		if err := os.WriteFile(filepath.Join(listDir, name), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	probe, err := os.Open(listDir)
	if err != nil {
		t.Fatal(err)
	}
	names, err := probe.Readdirnames(-1)
	probe.Close()
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for _, name := range names {
		if strings.HasPrefix(name, ".") {
			continue
		}
		want.WriteString(name + "\n")
	}

	dest = filepath.Join(dir, "out2")
	if err := downloadFile(mustURL(t, "file://"+listDir), dest, nil); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want.String() {
		t.Fatalf("listing = %q, want %q", got, want.String())
	}

	err = downloadFile(mustURL(t, "file://"+filepath.Join(dir, "missing")), filepath.Join(dir, "out3"), nil)
	var fe *fetchError
	if !errors.As(err, &fe) || fe.class != classNotFound {
		t.Fatalf("err = %v, want a classNotFound fetchError", err)
	}

	err = downloadFile(mustURL(t, "file://example.org/etc/passwd"), filepath.Join(dir, "out4"), nil)
	if !errors.As(err, &fe) || fe.class != classMisc {
		t.Fatalf("err = %v, want a classMisc fetchError", err)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestFetchErrorMessage(t *testing.T) {

	e := &fetchError{status: 206, err: errors.New("Requested range was not delivered by the server")}
	if got, want := e.Error(), "HTTP error 206 (curl error: Requested range was not delivered by the server)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := (&fetchError{status: 404}).Error(), "HTTP error 404"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestThrottleReaderIsCancellable(t *testing.T) {

	ctx, cancel := context.WithCancel(context.Background())
	r := newThrottleReader(ctx, strings.NewReader(strings.Repeat("x", 64*1024)), 1, nil)

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := io.ReadAll(r)
	if err == nil {
		t.Fatal("expected the read to be cancelled")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancellation took %v; the pacing sleep is not interruptible", elapsed)
	}
}

func TestHTTPConnectionsCapsConcurrency(t *testing.T) {
	var cur, peak int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&cur, 1)
		for {
			p := atomic.LoadInt64(&peak)
			if n <= p || atomic.CompareAndSwapInt64(&peak, p, n) {
				break
			}
		}
		time.Sleep(60 * time.Millisecond)
		atomic.AddInt64(&cur, -1)
		io.WriteString(w, "ok")
	}))
	defer srv.Close()

	client, err := newHTTPClient(NixConfig{HTTPConnections: 2})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(srv.URL)
			if err != nil {
				t.Error(err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}()
	}
	wg.Wait()

	if peak > 2 {
		t.Fatalf("peak concurrency = %d, want at most 2", peak)
	}
}
