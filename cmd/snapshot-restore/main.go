// snapshot-restore extracts a workspace archive into a fresh sandbox volume.
package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const maxEntries = 100_000

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: snapshot-restore ARCHIVE WORKSPACE MAX_EXPANDED_BYTES")
		os.Exit(2)
	}
	maxBytes, err := strconv.ParseInt(os.Args[3], 10, 64)
	if err == nil && maxBytes > 0 && maxBytes < math.MaxInt64 {
		err = restore(os.Args[1], os.Args[2], maxBytes)
	} else {
		err = errors.New("invalid expanded size limit")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func restore(archive, workspace string, maxBytes int64) error {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder, err := zstd.NewReader(file, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(64<<20))
	if err != nil {
		return err
	}
	defer decoder.Close()
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	return extract(root, decoder, maxBytes)
}

func archivePath(name string) bool {
	if path.IsAbs(name) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == ".." {
			return false
		}
	}
	return name != "" && path.Clean(name) != "."
}

func extract(root *os.Root, data io.Reader, maxBytes int64) error {
	bounded := &io.LimitedReader{R: data, N: maxBytes + 1}
	reader := tar.NewReader(bounded)
	type directory struct {
		name  string
		mode  os.FileMode
		mtime time.Time
	}
	var dirs []directory
	for entries := 0; ; entries++ {
		h, err := reader.Next()
		if bounded.N == 0 {
			return errors.New("expanded snapshot exceeds size limit")
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if entries >= maxEntries || !archivePath(h.Name) {
			return errors.New("snapshot has too many entries or an invalid path")
		}
		name := path.Clean(h.Name)
		mode := h.FileInfo().Mode().Perm()
		if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
			return err
		}
		if h.Typeflag == tar.TypeDir {
			if err := root.MkdirAll(name, 0755); err != nil {
				return err
			}
			dirs = append(dirs, directory{name, mode, h.ModTime})
			continue
		}
		if err := extractEntry(root, reader, h, name, mode, bounded.N-1); err != nil {
			return err
		}
	}
	// Consume the frame checksum and count any expanded bytes after the tar.
	if _, err := io.Copy(io.Discard, bounded); err != nil {
		return err
	}
	if bounded.N == 0 {
		return errors.New("expanded snapshot exceeds size limit")
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		dir := dirs[i]
		if err := restoreTime(root, dir.name, dir.mtime); err != nil {
			return err
		}
		if err := root.Chmod(dir.name, dir.mode); err != nil {
			return err
		}
	}
	return nil
}

func extractEntry(root *os.Root, reader io.Reader, h *tar.Header, name string, mode os.FileMode, remaining int64) error {
	switch h.Typeflag {
	case tar.TypeReg:
		if h.Size > remaining {
			return errors.New("expanded snapshot exceeds size limit")
		}
		out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, reader)
		if err == nil {
			err = out.Chmod(mode)
		}
		if err := errors.Join(err, out.Close()); err != nil {
			return err
		}
		return restoreTime(root, name, h.ModTime)
	case tar.TypeSymlink:
		target := path.Clean(path.Join(path.Dir(name), h.Linkname))
		if h.Linkname == "" || path.IsAbs(h.Linkname) || target == ".." || strings.HasPrefix(target, "../") {
			return errors.New("snapshot symlink leaves the workspace")
		}
		return root.Symlink(h.Linkname, name)
	case tar.TypeLink:
		if !archivePath(h.Linkname) {
			return errors.New("invalid snapshot hard link")
		}
		target := path.Clean(h.Linkname)
		info, err := root.Lstat(target)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("snapshot hard link target is not a regular file")
		}
		return root.Link(target, name)
	default:
		return errors.New("unsupported snapshot entry type")
	}
}

// Older archives can omit a usable timestamp.
func restoreTime(root *os.Root, name string, mtime time.Time) error {
	if mtime.IsZero() {
		return nil
	}
	return root.Chtimes(name, mtime, mtime)
}
