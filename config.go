package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type NixConfig struct {
	Tries                  int
	RetryDelay             time.Duration
	RetryDelayRateLimited  time.Duration
	RetryMaxDelay          time.Duration
	RetryJitter            bool
	ConnectTimeout         time.Duration
	StalledDownloadTimeout time.Duration
	HTTPConnections        int
	HTTP2                  bool
	UserAgentSuffix        string
	DownloadSpeed          int
	NetrcFile              string
	SSLCertFile            string
}

func defaultNixConfig() NixConfig {
	return NixConfig{
		Tries:                  5,
		RetryDelay:             100 * time.Millisecond,
		RetryDelayRateLimited:  5000 * time.Millisecond,
		RetryMaxDelay:          60000 * time.Millisecond,
		RetryJitter:            true,
		ConnectTimeout:         15 * time.Second,
		StalledDownloadTimeout: 300 * time.Second,
		HTTPConnections:        25,
		HTTP2:                  true,
		SSLCertFile:            defaultSSLCertFile(),
		NetrcFile:              filepath.Join(nixConfDir(), "netrc"),
	}
}

func loadNixConfig(overrides []confEntry) (NixConfig, error) {
	if _, err := exec.LookPath("nix"); err != nil {
		return nixConfigFromFiles(overrides)
	}
	return nixConfigFromCommand(overrides)
}

func nixConfigFromCommand(overrides []confEntry) (NixConfig, error) {
	cfg := defaultNixConfig()

	args := []string{"config", "show", "--json", "--extra-experimental-features", "nix-command"}
	for _, o := range overrides {
		args = append(args, "--option", o.name, o.value)
	}
	cmd := exec.Command("nix", args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {

		if msg := firstErrorLine(stderr.String()); msg != "" {
			return cfg, errors.New(msg)
		}
		return cfg, fmt.Errorf("running %s: %w", strings.Join(cmd.Args, " "), err)
	}

	forwardWarnings(stderr.String())

	var settings map[string]json.RawMessage
	if err := json.Unmarshal(out, &settings); err != nil {
		return cfg, fmt.Errorf("parsing nix config show output: %w", err)
	}

	value := func(name string) (json.RawMessage, bool) {
		raw, ok := settings[name]
		if !ok {
			return nil, false
		}
		var item struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(raw, &item); err != nil || len(item.Value) == 0 {
			return nil, false
		}
		return item.Value, true
	}

	type intSetting struct {
		name string
		dst  *int
	}
	ints := []intSetting{
		{"filetransfer-retry-attempts", &cfg.Tries},
		{"http-connections", &cfg.HTTPConnections},
		{"download-speed", &cfg.DownloadSpeed},
	}
	for _, s := range ints {
		if raw, ok := value(s.name); ok {
			n, err := jsonInt(raw)
			if err != nil {
				return cfg, fmt.Errorf("setting '%s' has invalid value %s", s.name, raw)
			}
			*s.dst = n
		}
	}

	type millisSetting struct {
		name string
		dst  *time.Duration
	}
	millis := []millisSetting{
		{"filetransfer-retry-delay", &cfg.RetryDelay},
		{"filetransfer-retry-delay-rate-limited", &cfg.RetryDelayRateLimited},
		{"filetransfer-retry-max-delay", &cfg.RetryMaxDelay},
	}
	for _, s := range millis {
		if raw, ok := value(s.name); ok {
			n, err := jsonInt(raw)
			if err != nil {
				return cfg, fmt.Errorf("setting '%s' has invalid value %s", s.name, raw)
			}
			*s.dst = time.Duration(n) * time.Millisecond
		}
	}

	type secondsSetting struct {
		name string
		dst  *time.Duration
	}
	seconds := []secondsSetting{
		{"connect-timeout", &cfg.ConnectTimeout},
		{"stalled-download-timeout", &cfg.StalledDownloadTimeout},
	}
	for _, s := range seconds {
		if raw, ok := value(s.name); ok {
			n, err := jsonInt(raw)
			if err != nil {
				return cfg, fmt.Errorf("setting '%s' has invalid value %s", s.name, raw)
			}
			*s.dst = time.Duration(n) * time.Second
		}
	}

	type boolSetting struct {
		name string
		dst  *bool
	}
	bools := []boolSetting{
		{"filetransfer-retry-jitter", &cfg.RetryJitter},
		{"http2", &cfg.HTTP2},
	}
	for _, s := range bools {
		if raw, ok := value(s.name); ok {
			var b bool
			if err := json.Unmarshal(raw, &b); err != nil {
				return cfg, fmt.Errorf("Boolean setting '%s' has invalid value %s", s.name, raw)
			}
			*s.dst = b
		}
	}

	type stringSetting struct {
		name string
		dst  *string
	}
	strs := []stringSetting{
		{"user-agent-suffix", &cfg.UserAgentSuffix},
		{"netrc-file", &cfg.NetrcFile},

		{"ssl-cert-file", &cfg.SSLCertFile},
	}
	for _, s := range strs {
		if raw, ok := value(s.name); ok {
			var v string
			if err := json.Unmarshal(raw, &v); err != nil {
				return cfg, fmt.Errorf("setting '%s' has invalid value %s", s.name, raw)
			}
			*s.dst = v
		}
	}

	return cfg, nil
}

func forwardWarnings(stderr string) {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "warning: ") {
			fmt.Fprintln(os.Stderr, line)
		}
	}
}

func firstErrorLine(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Try ") {
			continue
		}
		return strings.TrimPrefix(line, "error: ")
	}
	return ""
}

func jsonInt(raw json.RawMessage) (int, error) {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, err
	}
	if v, err := n.Int64(); err == nil {
		return int(v), nil
	}
	f, err := n.Float64()
	if err != nil {
		return 0, err
	}
	return int(f), nil
}

func nixConfigFromFiles(overrides []confEntry) (NixConfig, error) {
	cfg := defaultNixConfig()

	files := []string{filepath.Join(nixConfDir(), "nix.conf")}
	userFiles := nixUserConfFiles()
	for i := len(userFiles) - 1; i >= 0; i-- {
		files = append(files, userFiles[i])
	}

	for _, file := range files {

		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		if err := applyConfigText(&cfg, string(data), file); err != nil {
			return cfg, err
		}
	}

	if contents, ok := os.LookupEnv("NIX_CONFIG"); ok {
		if err := applyConfigText(&cfg, contents, "NIX_CONFIG"); err != nil {
			return cfg, err
		}
	}

	for _, o := range overrides {
		if err := applySetting(&cfg, o.name, o.value); err != nil {
			return cfg, err
		}
	}

	return cfg, nil
}

type confEntry struct {
	name  string
	value string
}

func applyConfigText(cfg *NixConfig, contents, path string) error {
	entries, err := parseConfigText(contents, path)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := applySetting(cfg, e.name, e.value); err != nil {
			return err
		}
	}
	return nil
}

func parseConfigText(contents, path string) ([]confEntry, error) {

	seen := map[string]bool{keyForPath(path): true}
	return parseConfigTextRec(contents, path, seen)
}

func keyForPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func parseConfigTextRec(contents, path string, seen map[string]bool) ([]confEntry, error) {
	var entries []confEntry

	for _, line := range strings.Split(contents, "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		if fields[0] == "include" || fields[0] == "!include" {
			if len(fields) != 2 {
				return nil, fmt.Errorf("syntax error in configuration line '%s' in %s", strings.TrimSpace(line), path)
			}
			included := fields[1]
			if !filepath.IsAbs(included) {
				included = filepath.Join(filepath.Dir(path), included)
			}
			data, err := os.ReadFile(included)
			if err != nil {
				if os.IsNotExist(err) && fields[0] != "!include" {
					return nil, fmt.Errorf("file %s included from %s not found", included, path)
				}

				continue
			}
			key := keyForPath(included)
			if seen[key] {
				return nil, fmt.Errorf("recursive include of %s in %s", included, path)
			}
			seen[key] = true
			sub, err := parseConfigTextRec(string(data), included, seen)
			delete(seen, key)
			if err != nil {
				return nil, err
			}
			entries = append(entries, sub...)
			continue
		}

		if len(fields) < 2 {
			return nil, fmt.Errorf("syntax error in configuration line '%s' in %s", strings.TrimSpace(line), path)
		}
		if fields[1] != "=" {
			return nil, fmt.Errorf("syntax error in configuration line '%s' in %s", strings.TrimSpace(line), path)
		}
		entries = append(entries, confEntry{
			name:  fields[0],
			value: strings.Join(fields[2:], " "),
		})
	}

	return entries, nil
}

func applySetting(cfg *NixConfig, name, value string) error {

	if strings.HasPrefix(name, "extra-") {
		return nil
	}

	switch name {
	case "filetransfer-retry-attempts", "download-attempts":
		return setInt(&cfg.Tries, name, value)
	case "http-connections", "binary-caches-parallel-connections":
		return setInt(&cfg.HTTPConnections, name, value)
	case "download-speed":
		return setInt(&cfg.DownloadSpeed, name, value)
	case "filetransfer-retry-delay":
		return setMillis(&cfg.RetryDelay, name, value)
	case "filetransfer-retry-delay-rate-limited":
		return setMillis(&cfg.RetryDelayRateLimited, name, value)
	case "filetransfer-retry-max-delay":
		return setMillis(&cfg.RetryMaxDelay, name, value)
	case "connect-timeout":
		return setSeconds(&cfg.ConnectTimeout, name, value)
	case "stalled-download-timeout":
		return setSeconds(&cfg.StalledDownloadTimeout, name, value)
	case "filetransfer-retry-jitter":
		return setBool(&cfg.RetryJitter, name, value)
	case "http2":
		return setBool(&cfg.HTTP2, name, value)
	case "user-agent-suffix":
		cfg.UserAgentSuffix = value
	case "netrc-file":
		cfg.NetrcFile = value
	case "ssl-cert-file":
		cfg.SSLCertFile = value
	}

	return nil
}

func setInt(dst *int, name, value string) error {
	n, err := parseInt(name, value)
	if err != nil {
		return err
	}
	*dst = n
	return nil
}

func setMillis(dst *time.Duration, name, value string) error {
	n, err := parseInt(name, value)
	if err != nil {
		return err
	}
	*dst = time.Duration(n) * time.Millisecond
	return nil
}

func setSeconds(dst *time.Duration, name, value string) error {
	n, err := parseInt(name, value)
	if err != nil {
		return err
	}
	*dst = time.Duration(n) * time.Second
	return nil
}

func setBool(dst *bool, name, value string) error {
	switch value {
	case "true", "yes", "1":
		*dst = true
	case "false", "no", "0":
		*dst = false
	default:
		return fmt.Errorf("Boolean setting '%s' has invalid value '%s'", name, value)
	}
	return nil
}

func parseInt(name, value string) (int, error) {
	s := value
	multiplier := 1
	if s != "" {
		unit := s[len(s)-1]
		switch unit {
		case 'k', 'K':
			multiplier = 1 << 10
		case 'm', 'M':
			multiplier = 1 << 20
		case 'g', 'G':
			multiplier = 1 << 30
		case 't', 'T':
			multiplier = 1 << 40
		default:
			if unit >= 'a' && unit <= 'z' || unit >= 'A' && unit <= 'Z' {
				return 0, fmt.Errorf("invalid unit specifier '%c'", unit)
			}
		}
		if multiplier != 1 {
			s = s[:len(s)-1]
		}
	}

	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("setting '%s' has invalid value '%s'", name, value)
	}
	return n * multiplier, nil
}

func nixConfDir() string {
	if dir := os.Getenv("NIX_CONF_DIR"); dir != "" {
		return dir
	}
	return "/etc/nix"
}

func nixUserConfFiles() []string {
	if v, ok := os.LookupEnv("NIX_USER_CONF_FILES"); ok {
		var files []string
		for _, p := range strings.Split(v, string(os.PathListSeparator)) {
			if p != "" {
				files = append(files, p)
			}
		}
		return files
	}

	var files []string
	for _, dir := range xdgConfigDirs() {
		files = append(files, filepath.Join(dir, "nix", "nix.conf"))
	}
	return files
}

func xdgConfigDirs() []string {
	var dirs []string
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		dirs = append(dirs, dir)
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".config"))
	}

	dirsEnv := os.Getenv("XDG_CONFIG_DIRS")
	if dirsEnv == "" {
		dirsEnv = "/etc/xdg"
	}
	for _, dir := range strings.Split(dirsEnv, string(os.PathListSeparator)) {
		if dir != "" {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func defaultSSLCertFile() string {
	for _, env := range []string{"NIX_SSL_CERT_FILE", "SSL_CERT_FILE"} {
		if v := os.Getenv(env); v != "" {
			return v
		}
	}
	for _, path := range []string{
		"/etc/ssl/certs/ca-certificates.crt",
		"/nix/var/nix/profiles/default/etc/ssl/certs/ca-bundle.crt",
	} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}
