# nix-bulkfetch-url

Fetch URLs and print their hashes in parallel, without touching the Nix store.

<div align="center">
  <img src="screenshot.webp" alt="screenshot">
</div>

## Features

- Worker pool size set with `-j`
- Reads `nix.conf` exactly like `nix-prefetch-url` does, so retry, timeout, proxy,
  netrc and CA behaviour match
- Failed downloads retried with the same exponential backoff and error
  classification Nix uses
- `--fail-fast` aborts the run on the first error
- `--unpack` sniffs the archive format from the file's bytes, like Nix
- One statically linked binary, no Go dependencies

## Install

Run it without installing:

```bash
nix run github:z1-0/nix-bulkfetch-url
```

Or install it into your profile:

```bash
nix profile install github:z1-0/nix-bulkfetch-url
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

## Dependencies

Hashing runs `nix-hash`. Unpacking needs `tar` for tar archives and `unzip` for
zip files, plus the decompressor for the compression used:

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

The extension column is only documentation: the format is detected from the
file's bytes, so a tarball served as `download?id=42`, or a zip with no
extension, still unpacks.

## Usage

`nix-bulkfetch-url` reads URLs from stdin, one per line: the same shape as a `wget -i`
file or an IANA `text/uri-list` ([RFC 2483](https://www.rfc-editor.org/rfc/rfc2483)).
`http://`, `https://` and `file://` work. Blank lines and lines starting with
`#` are skipped, and LF or CRLF both parse.

```bash
echo "https://example.com/archive.tar.gz" | nix-bulkfetch-url
```

There are no positional arguments, so `nix-bulkfetch-url urls.txt` fails. Pass the list
through a pipe or a redirect (`< urls.txt`).

### Flags

| Flag          | Default  | Description                                                 |
| ------------- | -------- | ----------------------------------------------------------- |
| `-j`          | `16`     | Concurrent workers; `http-connections` caps open transfers  |
| `--type`      | `sha256` | Hash algorithm: `md5`, `sha1`, `sha256`, `sha512`, `blake3` |
| `--format`    | `sri`    | Output format: `base16`, `base32`, `base64`, `sri`          |
| `--unpack`    | `false`  | Unpack archive and compute NAR hash                         |
| `--json`      | `false`  | Output as JSON                                              |
| `--fail-fast` | `false`  | Exit on first error                                         |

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

Boolean settings (`--filetransfer-retry-jitter`, `--http2`) take no value, so a bare
flag turns them on. The others take their value as the next argument.

`--option <name> <value>` sets any Nix setting, including ones not listed above.

## Configuration

Settings are read exactly as `nix-prefetch-url` reads them: the system
`nix.conf`, the user files, `NIX_CONFIG`, then command-line flags. The effective
values come from `nix config show --json`, so the installed Nix decides them,
including settings this program does not model. When that command is
unavailable, the same files are parsed directly.

Proxies are the one exception: they come from `http_proxy`, `https_proxy` and
`no_proxy`, not from `nix.conf`.

### Exit codes

The same two codes as `nix-prefetch-url`:

| Code | Meaning                                                   |
| ---- | --------------------------------------------------------- |
| `0`  | All URLs succeeded                                        |
| `1`  | Any URL failed, no input, or bad usage                    |

## Examples

### Hash a single URL

```bash
echo "https://github.com/user/repo/archive/v1.0.0.tar.gz" | nix-bulkfetch-url
```

### Batch hash every URL in a file

```bash
nix-bulkfetch-url -j 8 --json < urls.txt        # redirect
cat urls.txt | nix-bulkfetch-url -j 8 --json    # pipe, identical
```

### Unpack and compute NAR hash

`--unpack` downloads each archive, extracts it, and hashes the result as a NAR, which is
the hash you put in a Nix derivation's `sha256` field. This matches
`nix-prefetch-url --unpack`: an archive whose top level holds a single entry is hashed as
that entry, and an empty archive is an error.

```bash
nix-bulkfetch-url --unpack < urls.txt
```

### Pipe URLs from a script

```bash
grep -oP 'https://[^\s"]+\.tar\.gz' packages.nix | nix-bulkfetch-url --type blake3
```

### JSON output for scripting

```bash
nix-bulkfetch-url --json < urls.txt | jq '.[] | select(.error == null)'
```

## How it works

1. Read URLs from stdin.
2. Download them concurrently through a worker pool of N goroutines.
3. For each URL: fetch into a temp directory, unpack when `--unpack` is set, then hash
   with `nix-hash`.
4. Print one hash per line, or a JSON array with `--json`.
