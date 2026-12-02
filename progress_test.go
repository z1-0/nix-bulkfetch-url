package main

import (
	"strings"
	"testing"
	"time"
)

func TestFormatWorkerLineNarrowColumns(t *testing.T) {
	failed := &workerState{}
	failed.fail("connection refused")

	downloading := &workerState{}
	downloading.start("https://example.org/archive.tar.gz")
	downloading.update(1024, 4096)

	retrying := &workerState{}
	retrying.start("https://example.org/archive.tar.gz")
	retrying.retrying(1500*time.Millisecond, 2, 5)

	cases := []struct {
		name string
		ws   *workerState
	}{
		{"failed", failed},
		{"downloading", downloading},
		{"retrying", retrying},
	}

	for _, tt := range cases {
		for width := 0; width <= 12; width++ {
			line := formatWorkerLine(tt.ws, width)
			if got, want := visibleLen(line), min(width, 12); got > want {
				t.Fatalf("%s at width %d: %d visible runes, want at most %d (%q)",
					tt.name, width, got, want, line)
			}
		}
	}
}

func TestFormatWorkerLineFailedKeepsTagColoured(t *testing.T) {
	ws := &workerState{}
	ws.fail("boom")

	line := formatWorkerLine(ws, 40)
	if !strings.HasPrefix(line, "\033[31m[FAIL]\033[0m ") {
		t.Fatalf("wide column: got %q, want the tag coloured and the message plain", line)
	}

	line = formatWorkerLine(ws, 5)
	if line != "\033[31m[F...\033[0m" {
		t.Fatalf("narrow column: got %q, want the truncated tag fully coloured", line)
	}

	line = formatWorkerLine(ws, 3)
	if line != "\033[31m[FA\033[0m" {
		t.Fatalf("width 3: got %q, want the cut tag coloured and no ellipsis", line)
	}
}

func TestTruncateVisible(t *testing.T) {
	cases := []struct {
		in    string
		width int
		want  string
	}{
		{"abc", 0, ""},
		{"abc", 3, "abc"},
		{"abcd", 3, "abc"},
		{"abcdef", 5, "ab..."},
		{"abcdef", 4, "a..."},
		{"héllo", 4, "h..."},
	}
	for _, tt := range cases {
		if got := truncateVisible(tt.in, tt.width); got != tt.want {
			t.Fatalf("truncateVisible(%q, %d) = %q, want %q", tt.in, tt.width, got, tt.want)
		}
	}
}
