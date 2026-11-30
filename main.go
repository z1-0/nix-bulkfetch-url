package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
)

var (
	workers  = flag.Int("j", 16, "number of concurrent workers")
	hashType = flag.String("type", "sha256", "hash algorithm: md5, sha1, sha256, sha512, blake3")
	format   = flag.String("format", "sri", "hash output format: base16, base32, base64, sri")
	doUnpack = flag.Bool("unpack", false, "unpack archive and compute NAR hash")
	jsonOut  = flag.Bool("json", false, "output JSON format")
	timeout  = flag.Int("timeout", 300, "download timeout in seconds")
	failFast = flag.Bool("fail-fast", false, "exit on first error")
)

func init() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: nix-bulkfetch-url [OPTIONS]\n\n")
		fmt.Fprintf(os.Stderr, "Options:\n")
		w := tabwriter.NewWriter(os.Stderr, 0, 0, 2, ' ', 0)
		flag.VisitAll(func(f *flag.Flag) {
			prefix := "--"
			if len(f.Name) == 1 {
				prefix = "-"
			}
			fmt.Fprintf(w, "  %s\t%s\t(default %s)\n", prefix+f.Name, f.Usage, f.DefValue)
		})
		w.Flush()
	}
}

func main() {
	flag.Parse()

	fi, err := os.Stdin.Stat()
	if len(os.Args) == 1 && err == nil && (fi.Mode()&os.ModeCharDevice) != 0 {
		flag.Usage()
		os.Exit(0)
	}

	if *workers < 1 {
		fmt.Fprintf(os.Stderr, "error: -j must be at least 1, got %d\n", *workers)
		os.Exit(2)
	}

	if *timeout < 1 {
		fmt.Fprintf(os.Stderr, "error: --timeout must be at least 1 second, got %d\n", *timeout)
		os.Exit(2)
	}

	urls, err := readURLs(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading stdin: %v\n", err)
		os.Exit(2)
	}

	if len(urls) == 0 {
		fmt.Fprintf(os.Stderr, "no URLs provided\n")
		os.Exit(2)
	}

	opts := Options{
		Workers:  *workers,
		HashType: *hashType,
		Format:   *format,
		Unpack:   *doUnpack,
		Timeout:  *timeout,
		FailFast: *failFast,
	}

	results := WorkerPool(urls, opts)
	outputResults(results, *jsonOut)

	allSuccess := true
	anySuccess := false
	for _, r := range results {
		if r.Error != nil {
			allSuccess = false
		} else {
			anySuccess = true
		}
	}

	if allSuccess {
		os.Exit(0)
	} else if anySuccess {
		os.Exit(1)
	} else {
		os.Exit(2)
	}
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
			os.Exit(2)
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
