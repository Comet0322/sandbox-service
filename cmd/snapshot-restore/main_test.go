package main

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractWorkspace(t *testing.T) {
	headers := []tar.Header{
		{Name: "repo/", Typeflag: tar.TypeDir, Mode: 0750},
		{Name: "repo/data", Typeflag: tar.TypeReg, Mode: 0751, Size: 1},
		{Name: "repo/link", Typeflag: tar.TypeSymlink, Linkname: "data"},
		{Name: "repo/hard", Typeflag: tar.TypeLink, Linkname: "repo/data"},
	}
	folder, root := testRoot(t)
	if err := extract(root, archive(t, headers), 1<<20); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"data", "link", "hard"} {
		file := filepath.Join(folder, "repo", name)
		data, err := os.ReadFile(file)
		if err != nil || string(data) != "a" {
			t.Fatalf("%s: %q, %v", name, data, err)
		}
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != 0751 {
			t.Fatalf("%s did not preserve executable mode: %v", name, err)
		}
	}
}

func TestExtractRejectsUnsafeArchive(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry tar.Header
		limit int64
	}{
		{"outside path", tar.Header{Name: "../outside", Typeflag: tar.TypeReg}, 1 << 20},
		{"absolute path", tar.Header{Name: "/outside", Typeflag: tar.TypeReg}, 1 << 20},
		{"outside symlink", tar.Header{Name: "repo/link", Typeflag: tar.TypeSymlink, Linkname: "../../outside"}, 1 << 20},
		{"outside hardlink", tar.Header{Name: "repo/link", Typeflag: tar.TypeLink, Linkname: "../outside"}, 1 << 20},
		{"device", tar.Header{Name: "tty", Typeflag: tar.TypeChar}, 1 << 20},
		{"expansion", tar.Header{Name: "regular", Typeflag: tar.TypeReg, Size: 2048}, 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root := testRoot(t)
			if err := extract(root, archive(t, []tar.Header{tc.entry}), tc.limit); err == nil {
				t.Fatal("unsafe archive was accepted")
			}
		})
	}
}

func testRoot(t *testing.T) (string, *os.Root) {
	t.Helper()
	folder := t.TempDir()
	root, err := os.OpenRoot(folder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return folder, root
}

func archive(t *testing.T, headers []tar.Header) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	writer := tar.NewWriter(buf)
	for _, h := range headers {
		if err := writer.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(bytes.Repeat([]byte("a"), int(h.Size))); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf
}
