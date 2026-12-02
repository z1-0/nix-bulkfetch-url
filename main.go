package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
)

var settingNames = []string{
	"connect-timeout",
	"download-speed",
	"filetransfer-retry-attempts",
	"filetransfer-retry-delay",
	"filetransfer-retry-delay-rate-limited",
	"filetransfer-retry-jitter",
	"filetransfer-retry-max-delay",
	"http-connections",
	"http2",
	"netrc-file",
	"ssl-cert-file",
	"stalled-download-timeout",
	"user-agent-suffix",
}

func isSettingName(name string) bool {
	for _, n := range settingNames {
		if n == name {
			return true
		}
	}
	return false
}

var boolSettingNames = map[string]bool{
	"filetransfer-retry-jitter": true,
	"http2":                     true,
}

var (
	workers  = flag.Int("j", 16, "concurrent workers")
	hashType = flag.String("type", "sha256", "hash algorithm: md5, sha1, sha256, sha512, blake3")
	format   = flag.String("format", "sri", "hash output format: base16, base32, base64, sri")
	doUnpack = flag.Bool("unpack", false, "unpack archive and compute NAR hash")
	jsonOut  = flag.Bool("json", false, "output JSON format")
	failFast = flag.Bool("fail-fast", false, "exit on first error")
)

func init() {

	for _, name := range settingNames {
		usage := fmt.Sprintf("nix.conf setting %s", name)
		if boolSettingNames[name] {
			usage += " (boolean: no value, bare flag means true)"
		}
		flag.Var(&helpOnlySetting{name: name}, name, usage)
	}
	flag.Var(&helpOnlySetting{name: "option"}, "option",
		"set the Nix configuration setting name to value (overriding nix.conf)")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: nix-bulkfetch-url [OPTIONS]\n\n")
		fmt.Fprintf(os.Stderr, "Options:\n")
		w := tabwriter.NewWriter(os.Stderr, 0, 0, 2, ' ', 0)
		flag.VisitAll(func(f *flag.Flag) {
			prefix := "--"
			if len(f.Name) == 1 {
				prefix = "-"
			}
			fmt.Fprintf(w, "  %s\t%s\t(default %s)\n", prefix+f.Name, f.Usage, flagDefault(f))
		})
		w.Flush()
		fmt.Fprintf(os.Stderr, "\nSettings are read from nix.conf, NIX_CONFIG and the environment the same\nway nix-prefetch-url reads them. Flags override them.\n")
	}
}

type helpOnlySetting struct{ name string }

func (h *helpOnlySetting) String() string { return "" }

func (h *helpOnlySetting) Set(string) error {
	return fmt.Errorf("--%s should be handled by splitSettingArgs", h.name)
}

func flagDefault(f *flag.Flag) string {
	if _, ok := f.Value.(*helpOnlySetting); ok {
		return "from nix.conf"
	}
	return f.DefValue
}

func splitSettingArgs(args []string) (rest []string, overrides []confEntry, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]

		if arg == "--" {
			return append(rest, args[i:]...), overrides, nil
		}

		if len(arg) > 1 && arg[0] == '-' && strings.Contains(arg, "=") {
			return nil, nil, fmt.Errorf("unrecognised flag '%s'", arg)
		}

		if arg == "--option" {
			if i+2 >= len(args) {
				return nil, nil, fmt.Errorf("flag '--option' requires 2 argument(s), but only %d were given", len(args)-i-1)
			}
			overrides = append(overrides, confEntry{name: args[i+1], value: args[i+2]})
			i += 2
			continue
		}

		if strings.HasPrefix(arg, "--") {
			name := strings.TrimPrefix(arg, "--")
			if isSettingName(name) {
				if boolSettingNames[name] {
					overrides = append(overrides, confEntry{name: name, value: "true"})
					continue
				}
				if i+1 >= len(args) {
					return nil, nil, fmt.Errorf("flag '--%s' requires 1 argument(s), but only 0 were given", name)
				}
				i++
				overrides = append(overrides, confEntry{name: name, value: args[i]})
				continue
			}
		}

		if parts, ok := splitJoinedShortFlag(arg); ok {
			rest = append(rest, parts...)
			continue
		}

		rest = append(rest, arg)
	}

	return rest, overrides, nil
}

func splitJoinedShortFlag(arg string) ([]string, bool) {
	if len(arg) < 3 || arg[0] != '-' || arg[1] != 'j' {
		return nil, false
	}
	digits := arg[2:]
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return nil, false
		}
	}
	return []string{"-j", digits}, true
}

func main() {
	args, overrides, err := splitSettingArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	flag.CommandLine.Init(os.Args[0], flag.ContinueOnError)
	if err := flag.CommandLine.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) && slices.Contains(args, "--help") {
			os.Exit(0)
		}
		os.Exit(1)
	}

	fi, err := os.Stdin.Stat()
	if len(os.Args) == 1 && err == nil && (fi.Mode()&os.ModeCharDevice) != 0 {
		flag.Usage()
		os.Exit(0)
	}

	cfg, cfgErr := loadNixConfig(overrides)
	if cfgErr != nil {

		fmt.Fprintf(os.Stderr, "error: %v\n", cfgErr)
		os.Exit(1)
	}

	numWorkers := *workers
	if numWorkers < 1 {
		fmt.Fprintf(os.Stderr, "error: -j must be at least 1, got %d\n", numWorkers)
		os.Exit(1)
	}

	urls, err := readURLs(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading stdin: %v\n", err)
		os.Exit(1)
	}

	if len(urls) == 0 {
		fmt.Fprintf(os.Stderr, "no URLs provided\n")
		os.Exit(1)
	}

	opts := Options{
		Workers:  numWorkers,
		HashType: *hashType,
		Format:   *format,
		Unpack:   *doUnpack,
		FailFast: *failFast,
		Nix:      cfg,
	}

	results := WorkerPool(urls, opts)
	outputResults(results, *jsonOut)

	allSuccess := true
	for _, r := range results {
		if r.Error != nil {
			allSuccess = false
			break
		}
	}

	if allSuccess {
		os.Exit(0)
	}
	os.Exit(1)
}

func readURLs(r io.Reader) ([]string, error) {
	var urls []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		urls = append(urls, line)
	}
	return urls, scanner.Err()
}

func outputResults(results []Result, jsonMode bool) {
	if jsonMode {
		type jsonItem struct {
			URL   string `json:"url"`
			Hash  string `json:"hash,omitempty"`
			Error string `json:"error,omitempty"`
		}
		items := make([]jsonItem, 0, len(results))
		for _, r := range results {
			item := jsonItem{URL: r.URL}
			if r.Error != nil {
				item.Error = r.Error.Error()
				fmt.Fprintf(os.Stderr, "error: %s: %v\n", r.URL, r.Error)
			} else {
				item.Hash = r.Hash
			}
			items = append(items, item)
		}
		if err := json.NewEncoder(os.Stdout).Encode(items); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON output: %v\n", err)
			os.Exit(1)
		}
	} else {
		for _, r := range results {
			if r.Error != nil {
				fmt.Fprintf(os.Stderr, "error: %s: %v\n", r.URL, r.Error)
			} else {
				fmt.Println(r.Hash)
			}
		}
	}
}
