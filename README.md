# nix-bulkfetch-url

Fetch URLs and print their hashes in parallel, without touching the Nix store.

[![License](https://img.shields.io/badge/license-BSD%203--Clause-blue?style=flat-square)](LICENSE)
[![Nix flake](https://img.shields.io/badge/nix-flake-5277C3?style=flat-square)](flake.nix)
[![Go](https://img.shields.io/badge/go-1.26-00ADD8?style=flat-square)](go.mod)

<div align="center">
  <img src="screenshot.webp" alt="nix-bulkfetch-url progress display: one line per worker with live download size">
</div>

## Why

`nix-prefetch-url` handles one URL per call and writes every download into the Nix store. `nix-bulkfetch-url` reads a URL list, downloads concurrently into a temp directory, and prints the same hashes.

|                                  | `nix-prefetch-url`    | `nix-bulkfetch-url`                          |
| -------------------------------- | --------------------- | -------------------------------------------- |
| Input                            | one URL per call      | list on stdin, one per line                  |
| Concurrency                      | sequential            | `-j N` workers, capped by `http-connections` |
| Nix store                        | writes every download | temp dir, removed afterwards                 |
| Output                           | one hash per call     | hashes in input order, or `--json` array     |
| Retry, timeout, proxy, netrc, CA | Nix rules             | same rules, same `nix.conf`                  |
| Unpack                           | `--unpack`            | `--unpack`, format sniffed from bytes        |

## Install

```bash
nix profile install github:z1-0/nix-bulkfetch-url
```

From source:

```bash
git clone https://github.com/z1-0/nix-bulkfetch-url
cd nix-bulkfetch-url && nix develop && go build .
```

### As a flake input

Add it to your `flake.nix`:

```nix
inputs.nix-bulkfetch-url.url = "github:z1-0/nix-bulkfetch-url";
```

On NixOS, add the package in `configuration.nix`:

```nix
environment.systemPackages = [
  inputs.nix-bulkfetch-url.packages.${pkgs.system}.default
];
```

With Home Manager, add it in `home.nix`:

```nix
home.packages = [
  inputs.nix-bulkfetch-url.packages.${pkgs.system}.default
];
```

## Usage

URLs come from stdin: the same shape as a `wget -i` file or an IANA `text/uri-list` ([RFC 2483](https://www.rfc-editor.org/rfc/rfc2483)). `http://`, `https://` and `file://` work. Blank lines and lines starting with `#` are skipped. LF and CRLF both parse.

```bash
echo "https://example.com/archive.tar.gz" | nix-bulkfetch-url
```

There are no positional arguments, so `nix-bulkfetch-url urls.txt` fails. Pipe the list or redirect it (`< urls.txt`). Running with no arguments on a TTY prints usage.

### Flags

| Flag          | Default  | Description                                                 |
| ------------- | -------- | ----------------------------------------------------------- |
| `-j`          | `16`     | Concurrent workers; `http-connections` caps open transfers  |
| `--type`      | `sha256` | Hash algorithm: `md5`, `sha1`, `sha256`, `sha512`, `blake3` |
| `--format`    | `sri`    | Output format: `base16`, `base32`, `base64`, `sri`          |
| `--unpack`    | `false`  | Unpack archive and compute NAR hash                         |
| `--json`      | `false`  | Output as JSON                                              |
| `--fail-fast` | `false`  | Exit on first error                                         |

`blake3` needs Nix's `blake3-hashes` experimental feature enabled.

These Nix settings are also flags, each defaulting to its `nix.conf` value:

```
--connect-timeout                       --netrc-file
--download-speed                        --ssl-cert-file
--filetransfer-retry-attempts           --stalled-download-timeout
--filetransfer-retry-delay              --user-agent-suffix
--filetransfer-retry-delay-rate-limited
--filetransfer-retry-jitter
--filetransfer-retry-max-delay
--http-connections
--http2
```

`--option <name> <value>` sets any Nix setting, including ones not listed above.

> [!NOTE]
> `--flag=value` syntax is not accepted. Use `--flag value` or `--option name value`.

### Examples

Hash every URL in a file:

```bash
nix-bulkfetch-url -j 8 --json < urls.txt
```

Unpack archives and compute NAR hashes. This matches `nix-prefetch-url --unpack`: an archive whose top level holds a single entry is hashed as that entry, and an empty archive is an error.

```bash
nix-bulkfetch-url --unpack < urls.txt
```

Pull URLs out of a Nix file:

```bash
grep -oP 'https://[^\s"]+\.tar\.gz' packages.nix | nix-bulkfetch-url
```

Filter JSON output:

```bash
nix-bulkfetch-url --json < urls.txt | jq '.[] | select(.error == null)'
```

Each item has `url` plus either `hash` or `error`. Errors also go to stderr, and the exit code stays `1` if any URL failed.

```json
[
  { "url": "https://example.com/a.tar.gz", "hash": "sha256-..." },
  {
    "url": "https://example.com/missing.tar.gz",
    "error": "downloading: HTTP error 404"
  }
]
```

### Progress display

On a TTY, stderr shows one line per worker with live download size, retry countdown or failure. Up to 16 workers get a line; the rest still run without one. With `--fail-fast`, remaining URLs are cancelled and reported as context-cancelled errors.

## Configuration

Settings are read as `nix-prefetch-url` reads them: system `nix.conf`, user files, `NIX_CONFIG`, then command-line flags. Effective values come from `nix config show --json`, so the installed Nix decides them, including settings this program does not model. When `nix` is not on `PATH`, the same files are parsed directly.

Proxies are the exception: they come from `http_proxy`, `https_proxy` and `no_proxy`, not from `nix.conf`.

### Exit codes

| Code | Meaning                                |
| ---- | -------------------------------------- |
| `0`  | All URLs succeeded                     |
| `1`  | Any URL failed, no input, or bad usage |

## How it works

```mermaid
flowchart LR
    A[stdin URLs] --> B[worker pool]
    B --> C[download to temp dir]
    C --> D{unpack?}
    D -->|yes| E[extract, hash NAR]
    D -->|no| F[hash flat]
    E --> G[lines or JSON]
    F --> G
```

Transient failures retry with Nix's backoff rules, `Retry-After` handling, and range resume when the server supports it.

<details>
<summary><b>Unpack tools</b></summary>

Hashing runs `nix-hash`. Unpacking needs `tar` for tar archives and `unzip` for zip files, plus the decompressor for the compression used:

| Format                | Tools needed       |
| --------------------- | ------------------ |
| `.tar`                | `tar`              |
| `.tar.gz`, `.tgz`     | `tar` + `gzip`     |
| `.tar.xz`, `.txz`     | `tar` + `xz`       |
| `.tar.bz2`, `.tbz2`   | `tar` + `bzip2`    |
| `.tar.zst`, `.tzst`   | `tar` + `zstd`     |
| `.tar.lzma`, `.tlzma` | `tar` + `lzma`     |
| `.tar.lz`, `.tlz`     | `tar` + `lzip`     |
| `.tar.lz4`, `.tlz4`   | `tar` + `lz4`      |
| `.tar.lzo`, `.tlzo`   | `tar` + `lzop`     |
| `.tar.Z`, `.tZ`       | `tar` + `compress` |
| `.zip`                | `unzip`            |

Zip and lz4 archives are detected from their magic bytes. Everything else goes to `tar`, so the extension does not decide the format: a tarball served as `download?id=42`, or a zip with no extension, still unpacks.

</details>

## Limits

- Downloads never enter the Nix store, so `nix-store` queries and GC do not apply.
- No positional arguments, and no `--flag=value` syntax.
- Progress only renders when stderr is a TTY; pipes and logs get plain hash lines and stderr errors.
- Only `http://`, `https://` and `file://` URLs are accepted.
- Unpacking shells out to `tar` and `unzip`; hashing shells out to `nix-hash`.

## License

BSD 3-Clause. See [LICENSE](LICENSE).
