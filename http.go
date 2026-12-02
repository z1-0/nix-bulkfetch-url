package main

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

func userAgent(cfg NixConfig) string {
	ua := "curl/" + curlCompatVersion
	if v := nixVersion(); v != "" {
		ua += " Nix/" + v
	}
	if cfg.UserAgentSuffix != "" {
		ua += " " + cfg.UserAgentSuffix
	}
	return ua
}

const curlCompatVersion = "8.0.0"

var (
	nixVersionOnce sync.Once
	nixVersionVal  string
)

func nixVersion() string {
	nixVersionOnce.Do(func() {
		out, err := exec.Command("nix", "--version").Output()
		if err != nil {
			return
		}

		if fields := strings.Fields(string(out)); len(fields) > 0 {
			nixVersionVal = fields[len(fields)-1]
		}
	})
	return nixVersionVal
}

func netrcCredentials(path string, u *url.URL) (string, string, bool) {
	if path == "" || u == nil {
		return "", "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	return parseNetrc(string(data), u.Hostname())
}

type netrcEntry struct {
	login, password string
	found           bool
}

func (e netrcEntry) usable() bool {
	return e.found && (e.login != "" || e.password != "")
}

func parseNetrc(contents, host string) (string, string, bool) {
	l := &netrcLexer{src: preprocessNetrc(contents)}

	var (
		matchesHost           bool
		login, password       string
		hasLogin, hasPassword bool
	)

	reset := func() {
		login, password = "", ""
		hasLogin, hasPassword = false, false
	}

	endEntry := func() netrcEntry {
		e := netrcEntry{
			login:    login,
			password: password,
			found:    matchesHost && (hasLogin || hasPassword),
		}
		matchesHost = false
		reset()
		return e
	}

	for {
		_, kind, err := l.next(false)
		if err != nil {
			return "", "", false
		}

		if kind == netrcEOF || kind == netrcMachine || kind == netrcDefault || kind == netrcMacdef {
			if e := endEntry(); e.found {
				return e.login, e.password, e.usable()
			}
		}

		switch kind {
		case netrcEOF:
			return "", "", false
		case netrcMachine:
			if text, ok, err := l.literal(); err != nil {
				return "", "", false
			} else if ok {
				matchesHost = strings.EqualFold(text, host)
			}
		case netrcDefault:
			matchesHost = true
		case netrcMacdef:
			l.skipToEmptyLine()
		case netrcLogin:
			if text, ok, err := l.literal(); err != nil {
				return "", "", false
			} else if ok {
				login, hasLogin = text, true
			}
		case netrcPassword:
			if text, ok, err := l.literal(); err != nil {
				return "", "", false
			} else if ok {
				password, hasPassword = text, true
			}
		case netrcAccount:
			if _, _, err := l.literal(); err != nil {
				return "", "", false
			}
		}
	}
}

type netrcToken int

const (
	netrcLiteral netrcToken = iota
	netrcMachine
	netrcDefault
	netrcAccount
	netrcLogin
	netrcPassword
	netrcMacdef
	netrcJunk
	netrcEOF
)

func preprocessNetrc(contents string) string {
	var b strings.Builder
	for len(contents) > 0 {
		var line string
		if i := strings.IndexByte(contents, '\n'); i >= 0 {
			line, contents = contents[:i+1], contents[i+1:]
		} else {
			line, contents = contents, ""
		}
		line = strings.TrimLeft(line, " \t")
		if strings.HasPrefix(line, "#") {
			continue
		}
		b.WriteString(line)
	}
	return b.String()
}

type netrcLexer struct {
	src string
	pos int
}

func (l *netrcLexer) skipBlanks() {
	for l.pos < len(l.src) {
		switch l.src[l.pos] {
		case ' ', '\t', '\r', '\n':
			l.pos++
		default:
			return
		}
	}
}

func (l *netrcLexer) next(wantLiteral bool) (string, netrcToken, error) {
	l.skipBlanks()
	if l.pos >= len(l.src) {
		return "", netrcEOF, nil
	}

	if l.src[l.pos] == '"' {
		text, err := l.quoted()
		return text, netrcLiteral, err
	}

	start := l.pos
	for l.pos < len(l.src) && !isNetrcBlank(l.src[l.pos]) && !isNetrcNewline(l.src[l.pos]) {
		l.pos++
	}
	text := l.src[start:l.pos]
	if wantLiteral {
		return text, netrcLiteral, nil
	}
	return text, classifyNetrcWord(text), nil
}

func (l *netrcLexer) quoted() (string, error) {
	var b strings.Builder
	escape := false

	for i := l.pos + 1; i < len(l.src); i++ {
		c := l.src[i]
		if escape {
			escape = false
			switch c {
			case 'n':
				c = '\n'
			case 'r':
				c = '\r'
			case 't':
				c = '\t'
			}
			b.WriteByte(c)
			continue
		}
		switch c {
		case '\\':
			escape = true
		case '"':
			l.pos = i + 1
			return b.String(), nil
		default:
			b.WriteByte(c)
		}
	}
	return "", errNetrcSyntax
}

func (l *netrcLexer) literal() (text string, ok bool, err error) {
	text, kind, err := l.next(true)
	if err != nil || kind == netrcEOF {
		return "", false, err
	}
	return text, true, nil
}

func (l *netrcLexer) skipToEmptyLine() {
	for i := l.pos; i < len(l.src); i++ {
		switch l.src[i] {
		case '\r':
			continue
		case '\n':
			j := i + 1
			for j < len(l.src) && l.src[j] == '\r' {
				j++
			}
			if j < len(l.src) && l.src[j] == '\n' {
				l.pos = j
				return
			}
		}
	}
	l.pos = len(l.src)
}

func classifyNetrcWord(w string) netrcToken {
	switch {
	case len(w) == 7 && strings.EqualFold(w, "machine"):
		return netrcMachine
	case len(w) == 7 && strings.EqualFold(w, "default"):
		return netrcDefault
	case len(w) == 7 && strings.EqualFold(w, "account"):
		return netrcAccount
	case len(w) == 5 && strings.EqualFold(w, "login"):
		return netrcLogin
	case len(w) == 8 && strings.EqualFold(w, "password"):
		return netrcPassword
	case len(w) == 6 && strings.EqualFold(w, "macdef"):
		return netrcMacdef
	}
	return netrcJunk
}

var errNetrcSyntax = errors.New("netrc: syntax error")

func isNetrcBlank(c byte) bool {
	return c == ' ' || c == '\t'
}

func isNetrcNewline(c byte) bool {
	return c == '\r' || c == '\n'
}

func decodeBody(body io.Reader, contentEncoding string, transportOK func() bool) (io.Reader, *fetchError) {
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
		return body, nil

	case "gzip", "x-gzip":
		br := bufio.NewReader(body)
		zr, err := gzip.NewReader(br)
		if err != nil {

			if isTruncatedStream(err) && transportOK() {
				return strings.NewReader(""), nil
			}
			return nil, decodeFetchErr("gzip", err)
		}
		return zr, nil

	case "deflate":

		br := bufio.NewReader(body)
		if head, _ := br.Peek(2); isZlibHeader(head) {
			zr, err := zlib.NewReader(br)
			if err != nil {
				if isTruncatedStream(err) && transportOK() {
					return strings.NewReader(""), nil
				}
				return nil, decodeFetchErr("deflate", err)
			}
			return zr, nil
		}
		return flate.NewReader(br), nil

	default:
		return nil, &fetchError{class: classMisc, err: fmt.Errorf("unsupported Content-Encoding %q", contentEncoding)}
	}
}

func isTruncatedStream(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func decodeFetchErr(what string, err error) *fetchError {
	class := classTransient
	if isDecompressionError(err) {
		class = classMisc
	}
	return &fetchError{class: class, err: fmt.Errorf("decoding %s body: %w", what, err)}
}

func isDecompressionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) {
		return true
	}
	if errors.Is(err, zlib.ErrHeader) || errors.Is(err, zlib.ErrChecksum) {
		return true
	}
	var corrupt flate.CorruptInputError
	if errors.As(err, &corrupt) {
		return true
	}
	return false
}

func isZlibHeader(head []byte) bool {
	return len(head) == 2 && head[0]&0x0f == 8 && (uint16(head[0])<<8|uint16(head[1]))%31 == 0
}

type guardReader struct {
	r     io.Reader
	guard *stallGuard
}

func (g *guardReader) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	if n > 0 {
		g.guard.reset()
	}
	return n, err
}

type stallGuard struct {
	mu     sync.Mutex
	limit  time.Duration
	timer  *time.Timer
	cancel context.CancelFunc
	fired  bool
	paused bool
}

func newStallGuard(limit time.Duration, cancel context.CancelFunc) *stallGuard {
	g := &stallGuard{limit: limit, cancel: cancel}
	if limit > 0 {
		g.timer = time.AfterFunc(limit, g.trip)
	}
	return g
}

func (g *stallGuard) trip() {
	g.mu.Lock()
	if g.paused {
		g.mu.Unlock()
		return
	}
	g.fired = true
	g.mu.Unlock()
	g.cancel()
}

func (g *stallGuard) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timer != nil && !g.paused {
		g.timer.Reset(g.limit)
	}
}

func (g *stallGuard) pause() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paused = true
	if g.timer != nil {
		g.timer.Stop()
	}
}

func (g *stallGuard) resume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paused = false
	if g.timer != nil {
		g.timer.Reset(g.limit)
	}
}

func (g *stallGuard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timer != nil {
		g.timer.Stop()
	}
}

func (g *stallGuard) stalled() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fired
}
