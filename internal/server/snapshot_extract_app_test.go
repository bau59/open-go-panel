package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"testing"
)

func makeHomeArchive(t *testing.T, headers []*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range headers {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractSnapshotApplication(t *testing.T) {
	src := makeHomeArchive(t, []*tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0700},
		{Name: "./apps/demo/", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "./apps/demo/file", Typeflag: tar.TypeReg, Size: 3, Mode: 0600},
		{Name: "./apps/demo/link", Typeflag: tar.TypeLink, Linkname: "./apps/demo/file"},
		{Name: "./apps/demo/symlink", Typeflag: tar.TypeSymlink, Linkname: "file"},
		{Name: "./apps/demo-other/", Typeflag: tar.TypeDir},
		{Name: "./apps/demo-other/secret", Typeflag: tar.TypeReg, Size: 6},
		{Name: "./.ssh/key", Typeflag: tar.TypeReg, Size: 4},
	})
	var out bytes.Buffer
	if err := extractSnapshotApplication(context.Background(), bytes.NewReader(src), &out, "demo"); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		seen[h.Name] = true
		if h.Name == "./link" && h.Linkname != "./file" {
			t.Fatalf("bad hardlink: %s", h.Linkname)
		}
		if h.Name == "./file" {
			data, err := io.ReadAll(tr)
			if err != nil || string(data) != "xxx" || h.Mode != 0600 {
				t.Fatal("bad file data or mode")
			}
		}
	}
	for _, name := range []string{"./file", "./link", "./symlink"} {
		if !seen[name] {
			t.Fatalf("missing %s: %v", name, seen)
		}
	}
	if len(seen) != 4 {
		t.Fatalf("unexpected archive entries: %v", seen)
	}
}

func TestExtractSnapshotApplicationRejectsMissingAndUnsafe(t *testing.T) {
	for _, h := range []*tar.Header{
		{Name: "./apps/other/", Typeflag: tar.TypeDir},
		{Name: "./apps/demo/", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
		{Name: "./apps/demo/../escape", Typeflag: tar.TypeReg, Size: 1},
		{Name: "./apps/demo/link", Typeflag: tar.TypeLink, Linkname: "./apps/other/file"},
	} {
		t.Run(h.Name, func(t *testing.T) {
			src := makeHomeArchive(t, []*tar.Header{h})
			if err := extractSnapshotApplication(context.Background(), bytes.NewReader(src), io.Discard, "demo"); err == nil {
				t.Fatal("accepted invalid application archive")
			}
		})
	}
}
