package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

type archiveKind int

const (
	archiveEmpty archiveKind = iota
	archiveTar
	archiveZip
	archiveTarLz4
)

var lz4FrameMagic = []byte{0x04, 0x22, 0x4d, 0x18}

func detectArchive(path string) (archiveKind, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("opening archive: %w", err)
	}
	defer f.Close()

	var head [4]byte
	n, err := io.ReadFull(f, head[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return 0, fmt.Errorf("reading archive: %w", err)
	}
	if n == 0 {

		return archiveEmpty, nil
	}

	if n >= 4 {
		if head[0] == 'P' && head[1] == 'K' {
			switch {
			case head[2] == 3 && head[3] == 4,
				head[2] == 5 && head[3] == 6,
				head[2] == 7 && head[3] == 8:
				return archiveZip, nil
			}
		}
		if head == [4]byte(lz4FrameMagic) {
			return archiveTarLz4, nil
		}
	}

	return archiveTar, nil
}

func unpackWithSource(archivePath, destDir, sourceURL string) error {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("creating dest dir: %w", err)
	}

	kind, err := detectArchive(archivePath)
	if err != nil {
		return err
	}

	switch kind {
	case archiveEmpty:

		return nil

	case archiveZip:
		if err := run("unzip", "-q", archivePath, "-d", destDir); err != nil {
			return err
		}
		return nil

	case archiveTarLz4:
		if err := run("tar", "-I", "lz4", "-xf", archivePath, "-C", destDir); err != nil {
			if isEmptyDir(destDir) {
				return fmt.Errorf("failed to open archive: %w", err)
			}
			return err
		}
		return nil

	default:
		if err := run("tar", "xf", archivePath, "-C", destDir); err != nil {

			if isEmptyDir(destDir) {
				return fmt.Errorf("failed to open archive: Unrecognized archive format")
			}
			return err
		}
		return nil
	}
}

func isEmptyDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

func archiveRoot(dir, sourceURL string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("reading unpacked archive: %w", err)
	}

	switch len(entries) {
	case 0:
		return "", fmt.Errorf("archive '%s' is empty", sourceURL)
	case 1:
		return filepath.Join(dir, entries[0].Name()), nil
	default:
		return dir, nil
	}
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s failed: %w\noutput: %s", name, err, string(out))
	}
	return nil
}
