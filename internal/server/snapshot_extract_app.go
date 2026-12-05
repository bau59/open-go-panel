package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bau59/open-go-panel/internal/app"
	"github.com/bau59/open-go-panel/internal/state"
)

// Catalog application identities from the snapshot's own panel database,
// not the live server. Deleted apps can still be exported.
func (m *snapshotManager) snapshotApps(ctx context.Context, id, source string) ([]app.App, error) {
	var apps []app.App
	err := m.withServerArchive(ctx, id, source, "config.tar.gz", func(archive string) error {
		dir, err := os.MkdirTemp(snapshotRoot, ".app-catalog-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		f, err := os.Open(archive)
		if err != nil {
			return err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		path := filepath.Join(dir, "panel.db")
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return errors.New("snapshot panel database missing")
			}
			if err != nil {
				return err
			}
			if h.Name != "panel.db" {
				continue
			}
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
				return errors.New("invalid panel database entry")
			}
			dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(dst, tr)
			if err := errors.Join(copyErr, dst.Close()); err != nil {
				return err
			}
			break
		}
		saved, err := state.Open(path)
		if err != nil {
			return err
		}
		defer saved.Close()
		apps, err = app.New(saved, "", m.cfg.Users).List()
		return err
	})
	return apps, err
}

func validArchivedApp(a app.App) bool {
	return backupUsername.MatchString(a.User) && snapshotSegment.MatchString(a.Name) && filepath.Clean(a.Root) == filepath.Join("/home", a.User, "apps", a.Name)
}

func (m *snapshotManager) copyServerArchive(ctx context.Context, id, source, name string, dst io.Writer) error {
	idx, err := m.serverSnapshotIndex(ctx, id, source)
	if err != nil {
		return err
	}
	item, err := snapshotEntry(idx, name)
	if err != nil {
		return err
	}
	h := sha256.New()
	counter := &snapshotByteCounter{}
	writer := io.MultiWriter(dst, h, counter)
	if source == "cloud" {
		client, root, err := m.cfg.Databases.YandexStorage()
		if err != nil {
			return err
		}
		if err := client.DownloadArchiveTo(ctx, root+"/server/"+id+"/"+name, writer); err != nil {
			return err
		}
	} else {
		f, err := os.Open(filepath.Join(snapshotRoot, id, filepath.FromSlash(name)))
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := io.Copy(writer, f); err != nil {
			return err
		}
	}
	if counter.n != item.Size || hex.EncodeToString(h.Sum(nil)) != item.SHA256 {
		return errors.New("snapshot archive failed integrity check")
	}
	return nil
}

// Repackage only apps/<name>. The complete source is still read and checked.
// No root-owned extraction of untrusted archive paths is performed.
func extractSnapshotApplication(ctx context.Context, src io.Reader, dst io.Writer, name string) (err error) {
	if !snapshotSegment.MatchString(name) {
		return errors.New("invalid application name")
	}
	gz, err := gzip.NewReader(src)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	out := gzip.NewWriter(dst)
	defer func() {
		if e := out.Close(); err == nil {
			err = e
		}
	}()
	tw := tar.NewWriter(out)
	defer func() {
		if e := tw.Close(); err == nil {
			err = e
		}
	}()
	prefix := "apps/" + name
	relative := func(path string) (string, bool, error) {
		path = strings.TrimSuffix(strings.TrimPrefix(path, "./"), "/")
		if path != prefix && !strings.HasPrefix(path, prefix+"/") {
			return "", false, nil
		}
		clean, err := cleanArchiveName(path)
		if err != nil {
			return "", true, err
		}
		if clean == prefix {
			return ".", true, nil
		}
		return "./" + strings.TrimPrefix(clean, prefix+"/"), true, nil
	}
	foundRoot := false
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		rel, match, err := relative(h.Name)
		if err != nil {
			return err
		}
		if !match {
			continue
		}
		if seen[rel] {
			return fmt.Errorf("duplicate application archive entry: %s", rel)
		}
		seen[rel] = true
		if rel == "." {
			if h.Typeflag != tar.TypeDir {
				return errors.New("application root is not a directory")
			}
			foundRoot = true
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeRegA, tar.TypeDir, tar.TypeSymlink:
		case tar.TypeLink:
			target, match, err := relative(h.Linkname)
			if err != nil {
				return err
			}
			if !match || target == "." {
				return errors.New("application archive contains an external hard link")
			}
			h.Linkname = target
		default:
			return fmt.Errorf("unsupported application archive entry: %s", rel)
		}
		h.Name = rel
		h.Format = tar.FormatPAX
		// Explicit path and linkpath records from the original archive must
		// not override the rewritten paths. Preserve xattrs/ACLs.
		for key := range h.PAXRecords {
			if key == "path" || key == "linkpath" || strings.HasPrefix(key, "GNU.sparse.") {
				delete(h.PAXRecords, key)
			}
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if h.Size > 0 {
			if _, err := io.Copy(tw, tr); err != nil {
				return err
			}
		}
	}
	if !foundRoot {
		return errors.New("application directory not present in snapshot")
	}
	_, err = io.Copy(io.Discard, gz)
	return err
}

func (m *snapshotManager) withSelectedAppArchive(ctx context.Context, id, source string, a app.App, use func(string) error) error {
	if !validArchivedApp(a) {
		return errors.New("unsupported application root")
	}
	if err := os.MkdirAll(snapshotRoot, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(snapshotRoot, ".app-export-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, a.Name+".tar.gz")
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := m.copyServerArchive(child, id, source, "files/"+a.User+".tar.gz", writer)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	extractErr := extractSnapshotApplication(child, reader, dst, a.Name)
	if extractErr != nil {
		cancel()
	}
	_ = reader.Close()
	sourceErr := <-done
	if err := errors.Join(extractErr, sourceErr, dst.Close()); err != nil {
		return err
	}
	return use(path)
}

type snapshotByteCounter struct{ n int64 }

func (c *snapshotByteCounter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }
