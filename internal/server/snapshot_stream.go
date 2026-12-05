package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/bau59/open-go-panel/internal/yandexdisk"
)

func streamSnapshotFile(ctx context.Context, client yandexdisk.Client, root string, idx *snapshotIndex, name string, produce func(io.Writer) error) error {
	if !validSnapshotPath(name) {
		return errors.New("invalid snapshot file")
	}
	manifest, hash, err := client.UploadStream(ctx, root+"/"+name, produce)
	if err != nil {
		return fmt.Errorf("upload %s: %w", name, err)
	}
	idx.Files = append(idx.Files, snapshotFile{Path: name, Size: manifest.Size, SHA256: hash})
	return nil
}

// The final manifest is the only completion marker. Failed transfers never
// become restore points. Clean up only this unique, unpublished directory.
func publishStreamSnapshot(ctx context.Context, client yandexdisk.Client, remote string, idx *snapshotIndex, collect func(string) error) (err error) {
	root := remote + "/" + idx.ID
	if err := client.Check(ctx, root); err != nil {
		return err
	}
	publishing := false
	defer func() {
		if err == nil || publishing {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if e := client.DeleteDirectory(cleanup, root); e != nil && !errors.Is(e, yandexdisk.ErrNotFound) {
			err = errors.Join(err, fmt.Errorf("cleanup incomplete snapshot: %w", e))
		}
	}()
	if err = collect(root); err != nil {
		return err
	}
	if err = validateSnapshotIndex(*idx, idx.ID); err != nil {
		return err
	}
	// If acknowledgement is lost, leave the directory intact: the final
	// manifest may already exist. Inventory distinguishes incomplete copies.
	publishing = true
	return client.PutJSON(ctx, root+"/manifest.json", idx)
}

func streamSnapshotArchive(ctx context.Context, owner, root string, dst io.Writer) error {
	cmd := exec.CommandContext(ctx, "runuser", "-u", owner, "--", "/usr/bin/tar", "--acls", "--xattrs", "-czf", "-", "-C", root, ".")
	diagnostics := &snapshotArchiveDiagnostics{}
	cmd.Stdout = dst
	cmd.Stderr = diagnostics
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("archive %s: %w: %s", root, err, diagnostics.String())
	}
	return nil
}

func (m *snapshotManager) streamServerSnapshot(ctx context.Context, client yandexdisk.Client, remote string) error {
	idx := snapshotIndex{Version: 1, CreatedAt: time.Now().UTC()}
	idx.ID = idx.CreatedAt.Format(snapshotStamp)
	if err := os.MkdirAll(snapshotRoot, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(snapshotRoot, ".config-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return publishStreamSnapshot(ctx, client, remote, &idx, func(root string) error {
		write := func(name string, produce func(io.Writer) error) error {
			return streamSnapshotFile(ctx, client, root, &idx, name, produce)
		}
		if err := write("config.tar.gz", func(dst io.Writer) error { return buildSnapshotConfigTo(ctx, m.cfg, dir, dst) }); err != nil {
			return err
		}
		users, err := m.cfg.Users.List(ctx)
		if err != nil {
			return err
		}
		for _, u := range users {
			if !backupUsername.MatchString(u.Username) || u.Home != "/home/"+u.Username {
				return fmt.Errorf("unsupported home for %s", u.Username)
			}
			if err := write("files/"+u.Username+".tar.gz", func(dst io.Writer) error { return streamSnapshotArchive(ctx, u.Username, u.Home, dst) }); err != nil {
				return err
			}
		}
		dbs, err := m.cfg.Databases.List()
		if err != nil {
			return err
		}
		for _, db := range dbs {
			name := "databases/" + db.Engine + "/" + db.Name + ".sql.gz"
			if err := write(name, func(dst io.Writer) error { return m.cfg.Databases.BackupStream(ctx, db.ID, dst) }); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *snapshotManager) streamAppSnapshot(ctx context.Context, client yandexdisk.Client, remote string, id int64) error {
	a, err := m.cfg.Apps.Get(id)
	if err != nil {
		return err
	}
	if !backupUsername.MatchString(a.User) || !snapshotSegment.MatchString(a.Name) || filepath.Clean(a.Root) != filepath.Join("/home", a.User, "apps", a.Name) {
		return errors.New("unsupported application root")
	}
	idx := snapshotIndex{Version: 1, CreatedAt: time.Now().UTC(), AppID: id, Owner: a.User, Application: a.Name}
	idx.ID = idx.CreatedAt.Format(snapshotStamp)
	return publishStreamSnapshot(ctx, client, remote, &idx, func(root string) error {
		write := func(name string, produce func(io.Writer) error) error {
			return streamSnapshotFile(ctx, client, root, &idx, name, produce)
		}
		return collectAppSnapshot(ctx, m.cfg, id, &idx, write, func(owner, dir, name string) error {
			return write(name, func(dst io.Writer) error { return streamSnapshotArchive(ctx, owner, dir, dst) })
		})
	})
}
