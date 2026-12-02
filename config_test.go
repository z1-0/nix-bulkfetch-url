package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseConfigText(t *testing.T) {
	dir := t.TempDir()
	included := filepath.Join(dir, "included.conf")
	if err := os.WriteFile(included, []byte("filetransfer-retry-delay = 250\n"), 0644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		contents string
		want     int
		wantErr  bool
	}{
		{"plain", "filetransfer-retry-attempts = 7\n", 1, false},
		{"no spaces around equals is a syntax error", "filetransfer-retry-attempts=7\n", 0, true},
		{"trailing comment", "filetransfer-retry-attempts = 7 # seven\n", 1, false},
		{"leading comment", "# note\nfiletransfer-retry-attempts = 7\n", 1, false},
		{"extra whitespace", "  filetransfer-retry-attempts   =   7  \n", 1, false},
		{"blank lines", "\n\nfiletransfer-retry-attempts = 7\n\n", 1, false},
		{"last duplicate wins", "filetransfer-retry-attempts = 1\nfiletransfer-retry-attempts = 9\n", 2, false},
		{"include", "include " + included + "\n", 1, false},
		{"missing include fails", "include " + filepath.Join(dir, "nope.conf") + "\n", 0, true},
		{"missing bang include is ignored", "!include " + filepath.Join(dir, "nope.conf") + "\n", 0, false},
		{"unknown setting ignored", "not-a-nix-setting = 1\n", 1, false},
		{"extra- on scalar ignored", "extra-filetransfer-retry-attempts = 9\n", 1, false},
		{"bare word fails", "this is not valid\n", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseConfigText(tt.contents, "test.conf")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %d entries", len(got))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != tt.want {
				t.Fatalf("got %d entries, want %d: %+v", len(got), tt.want, got)
			}
		})
	}
}

func TestSplitSettingArgs(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantRest  []string
		overrides []confEntry
		wantErr   bool
	}{
		{
			name:      "--option takes two arguments",
			args:      []string{"--option", "http-connections", "3"},
			overrides: []confEntry{{"http-connections", "3"}},
		},
		{
			name:      "--setting takes one, separate argument",
			args:      []string{"--http-connections", "3"},
			overrides: []confEntry{{"http-connections", "3"}},
		},
		{
			name:    "--setting=value is rejected, like Nix",
			args:    []string{"--http-connections=3"},
			wantErr: true,
		},
		{
			name:    "--type=value is rejected, like Nix",
			args:    []string{"--type=sha256"},
			wantErr: true,
		},
		{
			name:    "--unpack=value is rejected, like Nix",
			args:    []string{"--unpack=true"},
			wantErr: true,
		},
		{
			name:    "--json=value is rejected, like Nix",
			args:    []string{"--json=true"},
			wantErr: true,
		},
		{
			name:    "-jN=value is rejected, like Nix",
			args:    []string{"-j=8"},
			wantErr: true,
		},
		{
			name:      "a value may contain =",
			args:      []string{"--user-agent-suffix", "a=b"},
			overrides: []confEntry{{"user-agent-suffix", "a=b"}},
		},
		{
			name:      "a boolean setting takes no value",
			args:      []string{"--http2"},
			overrides: []confEntry{{"http2", "true"}},
		},
		{
			name:      "a boolean setting does not swallow the next flag",
			args:      []string{"--filetransfer-retry-jitter", "--json"},
			wantRest:  []string{"--json"},
			overrides: []confEntry{{"filetransfer-retry-jitter", "true"}},
		},
		{
			name:    "a boolean setting with =value is rejected, like Nix",
			args:    []string{"--http2=false"},
			wantErr: true,
		},
		{
			name: "order is preserved across both spellings",
			args: []string{"--option", "http-connections", "3", "--http-connections", "7"},
			overrides: []confEntry{
				{"http-connections", "3"},
				{"http-connections", "7"},
			},
		},
		{
			name:      "unrelated flags pass through",
			args:      []string{"-j", "4", "--json", "--unpack"},
			wantRest:  []string{"-j", "4", "--json", "--unpack"},
			overrides: nil,
		},
		{
			name:      "a setting flag does not swallow the next flag",
			args:      []string{"--user-agent-suffix", "x", "--json"},
			wantRest:  []string{"--json"},
			overrides: []confEntry{{"user-agent-suffix", "x"}},
		},
		{
			name:      "empty value is allowed",
			args:      []string{"--user-agent-suffix", ""},
			overrides: []confEntry{{"user-agent-suffix", ""}},
		},
		{
			name:    "--option with one argument is rejected",
			args:    []string{"--option", "http-connections"},
			wantErr: true,
		},
		{
			name:    "--option=name is rejected, like Nix",
			args:    []string{"--option=http-connections"},
			wantErr: true,
		},
		{
			name:    "a setting flag with no value is rejected",
			args:    []string{"--http-connections"},
			wantErr: true,
		},
		{
			name:     "-- stops flag processing",
			args:     []string{"--json", "--", "--option", "x", "y"},
			wantRest: []string{"--json", "--", "--option", "x", "y"},
		},
		{
			name:     "-jN is split, as nix-prefetch-url accepts it",
			args:     []string{"-j1"},
			wantRest: []string{"-j", "1"},
		},
		{
			name:     "-jN is split mid-command line",
			args:     []string{"--json", "-j8", "--unpack"},
			wantRest: []string{"--json", "-j", "8", "--unpack"},
		},
		{
			name:     "-jN does not touch other short flags",
			args:     []string{"-v"},
			wantRest: []string{"-v"},
		},
		{
			name:     "-j with a non-numeric suffix is left alone",
			args:     []string{"-jx"},
			wantRest: []string{"-jx"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rest, overrides, err := splitSettingArgs(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(rest) != len(tt.wantRest) {
				t.Fatalf("rest = %v, want %v", rest, tt.wantRest)
			}
			for i := range rest {
				if rest[i] != tt.wantRest[i] {
					t.Fatalf("rest = %v, want %v", rest, tt.wantRest)
				}
			}
			if len(overrides) != len(tt.overrides) {
				t.Fatalf("overrides = %v, want %v", overrides, tt.overrides)
			}
			for i := range overrides {
				if overrides[i] != tt.overrides[i] {
					t.Fatalf("overrides = %v, want %v", overrides, tt.overrides)
				}
			}
		})
	}
}

func TestOverridesBeatFiles(t *testing.T) {

	dir := t.TempDir()
	confDir := filepath.Join(dir, "conf")
	if err := os.Mkdir(confDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "nix.conf"), []byte("http-connections = 3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NIX_CONF_DIR", confDir)
	t.Setenv("NIX_CONFIG", "http-connections = 5\n")
	t.Setenv("NIX_USER_CONF_FILES", filepath.Join(dir, "nonexistent"))

	cfg, err := nixConfigFromFiles(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPConnections != 5 {
		t.Fatalf("without an override got %d, want NIX_CONFIG's 5", cfg.HTTPConnections)
	}

	cfg, err = nixConfigFromFiles([]confEntry{{"http-connections", "9"}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPConnections != 9 {
		t.Fatalf("with an override got %d, want 9", cfg.HTTPConnections)
	}

	cfg, err = nixConfigFromFiles([]confEntry{
		{"http-connections", "9"},
		{"http-connections", "11"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPConnections != 11 {
		t.Fatalf("got %d, want the last override 11", cfg.HTTPConnections)
	}
}

func TestParseIntUnitSuffix(t *testing.T) {
	tests := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"7", 7, false},
		{"1K", 1024, false},
		{"1k", 1024, false},
		{"2M", 2 << 20, false},
		{"1G", 1 << 30, false},
		{"1T", 1 << 40, false},
		{"-1", 0, true},
		{"abc", 0, true},
		{"0x10", 0, true},
		{"1X", 0, true},
	}

	for _, tt := range tests {
		got, err := parseInt("setting", tt.in)
		if tt.wantErr {
			if err == nil {
				t.Fatalf("parseInt(%q): expected an error, got %d", tt.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("parseInt(%q): %v", tt.in, err)
		}
		if got != tt.want {
			t.Fatalf("parseInt(%q) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestSetBool(t *testing.T) {
	for _, in := range []string{"true", "yes", "1"} {
		var b bool
		if err := setBool(&b, "s", in); err != nil || !b {
			t.Fatalf("setBool(%q) = %v, %v; want true", in, b, err)
		}
	}
	for _, in := range []string{"false", "no", "0"} {
		b := true
		if err := setBool(&b, "s", in); err != nil || b {
			t.Fatalf("setBool(%q) = %v, %v; want false", in, b, err)
		}
	}
	for _, in := range []string{"TRUE", "off", ""} {
		var b bool
		if err := setBool(&b, "s", in); err == nil {
			t.Fatalf("setBool(%q): expected an error", in)
		}
	}
}

func TestRetryDelayMatchesNix(t *testing.T) {
	cfg := defaultNixConfig()
	cfg.RetryDelay = 100 * time.Millisecond
	cfg.RetryMaxDelay = 60000 * time.Millisecond
	cfg.RetryJitter = false

	want := []time.Duration{100, 200, 400, 800, 1600}
	for i, w := range want {
		got := retryDelay(cfg, i+1, false, 0)
		if got != w*time.Millisecond {
			t.Fatalf("retryDelay(attempt=%d) = %v, want %v", i+1, got, w*time.Millisecond)
		}
	}
}

func TestRetryDelayHonoursRetryAfterAndCeiling(t *testing.T) {
	cfg := defaultNixConfig()
	cfg.RetryJitter = false
	cfg.RetryDelay = 100 * time.Millisecond
	cfg.RetryMaxDelay = 500 * time.Millisecond

	if got := retryDelay(cfg, 10, false, 0); got != 500*time.Millisecond {
		t.Fatalf("backoff should cap at RetryMaxDelay, got %v", got)
	}

	if got := retryDelay(cfg, 1, false, 3*time.Second); got != 3*time.Second {
		t.Fatalf("Retry-After should win over backoff, got %v", got)
	}

	rl := cfg
	rl.RetryMaxDelay = 60000 * time.Millisecond
	rl.RetryDelayRateLimited = 5 * time.Second
	if got := retryDelay(rl, 1, true, 0); got != 5*time.Second {
		t.Fatalf("rate-limited base should apply, got %v", got)
	}
}

func TestRetryDelayJitterStaysInRange(t *testing.T) {
	cfg := defaultNixConfig()
	cfg.RetryJitter = true
	cfg.RetryDelay = 100 * time.Millisecond
	cfg.RetryMaxDelay = 200 * time.Millisecond

	for i := 0; i < 200; i++ {
		got := retryDelay(cfg, 2, false, 0)
		if got < 0 || got > 200*time.Millisecond {
			t.Fatalf("jittered delay %v outside [0, 200ms]", got)
		}
	}

	for i := 0; i < 200; i++ {
		got := retryDelay(cfg, 2, false, time.Second)
		if got < time.Second || got > 1200*time.Millisecond {
			t.Fatalf("jittered delay %v outside [1s, 1.2s]", got)
		}
	}
}

func TestClassifyStatus(t *testing.T) {
	tests := map[int]errorClass{
		401: classUnauthorized,
		407: classUnauthorized,
		403: classForbidden,
		404: classNotFound,
		410: classNotFound,
		408: classTransient,
		429: classTransient,
		400: classMisc,
		418: classMisc,
		501: classMisc,
		505: classMisc,
		511: classMisc,
		500: classTransient,
		502: classTransient,
		503: classTransient,
	}
	for code, want := range tests {
		if got := classifyStatus(code); got != want {
			t.Fatalf("classifyStatus(%d) = %v, want %v", code, got, want)
		}
	}
}

func TestParseNetrc(t *testing.T) {
	contents := `# credentials for the mirror
machine example.org
  login alice
  password s3cret

machine other.org login bob password hunter2

default login fallback password fallbackpw
`

	if login, pass, ok := parseNetrc(contents, "example.org"); !ok || login != "alice" || pass != "s3cret" {
		t.Fatalf("example.org: got %q/%q ok=%v", login, pass, ok)
	}
	if login, pass, ok := parseNetrc(contents, "other.org"); !ok || login != "bob" || pass != "hunter2" {
		t.Fatalf("other.org: got %q/%q ok=%v", login, pass, ok)
	}
	if login, pass, ok := parseNetrc(contents, "unknown.org"); !ok || login != "fallback" || pass != "fallbackpw" {
		t.Fatalf("default entry: got %q/%q ok=%v", login, pass, ok)
	}
	if _, _, ok := parseNetrc("machine example.org login alice password pw\n", "absent.org"); ok {
		t.Fatal("expected no credentials for an unlisted host")
	}
}

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("120"); got != 120*time.Second {
		t.Fatalf("delay-seconds: got %v", got)
	}
	if got := parseRetryAfter(""); got != 0 {
		t.Fatalf("empty: got %v", got)
	}
	if got := parseRetryAfter("-5"); got != 0 {
		t.Fatalf("negative: got %v", got)
	}
	if got := parseRetryAfter("not-a-date"); got != 0 {
		t.Fatalf("garbage: got %v", got)
	}
}
