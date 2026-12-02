package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDetectArchive(t *testing.T) {
	dir := t.TempDir()

	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
		return path
	}

	tests := []struct {
		name string
		data []byte
		want archiveKind
	}{
		{"empty", nil, archiveEmpty},
		{"zip local header", []byte("PK\x03\x04rest"), archiveZip},
		{"zip end of central dir", []byte("PK\x05\x06rest"), archiveZip},
		{"zip spanned", []byte("PK\x07\x08rest"), archiveZip},
		{"lz4 frame", []byte{0x04, 0x22, 0x4d, 0x18}, archiveTarLz4},
		{"gzip tar", []byte{0x1f, 0x8b, 0x08, 0x00}, archiveTar},
		{"xz tar", []byte{0xfd, '7', 'z', 'X'}, archiveTar},
		{"zstd tar", []byte{0x28, 0xb5, 0x2f, 0xfd}, archiveTar},
		{"bzip2 tar", []byte("BZh9"), archiveTar},
		{"plain tar", []byte("a.txt\x00\x00\x00"), archiveTar},
		{"plain text", []byte("just text\n"), archiveTar},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := write(tt.name, tt.data)
			got, err := detectArchive(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("detectArchive = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestArchiveRoot(t *testing.T) {
	dir := t.TempDir()

	if _, err := archiveRoot(dir, "https://example.org/x.tar.gz"); err == nil {
		t.Fatal("expected an empty archive to be an error")
	} else if want := "archive 'https://example.org/x.tar.gz' is empty"; err.Error() != want {
		t.Fatalf("got %q, want %q", err.Error(), want)
	}

	if err := os.Mkdir(filepath.Join(dir, "top"), 0755); err != nil {
		t.Fatal(err)
	}
	root, err := archiveRoot(dir, "u")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "top"); root != want {
		t.Fatalf("got %q, want %q", root, want)
	}

	if err := os.WriteFile(filepath.Join(dir, "second"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	root, err = archiveRoot(dir, "u")
	if err != nil {
		t.Fatal(err)
	}
	if root != dir {
		t.Fatalf("got %q, want the directory %q", root, dir)
	}
}
