package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/bau59/open-go-panel/internal/app"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Read an existing index without retrieving the entire snapshot.
func (m *snapshotManager) serverSnapshotIndex(ctx context.Context, id, source string) (snapshotIndex, error) {
	var idx snapshotIndex
	if !validSnapshotID(id) {
		return idx, errors.New("invalid snapshot ID")
	}
	switch source {
	case "local":
		var err error
		idx, err = readSnapshotIndex(filepath.Join(snapshotRoot, id), id)
		if err != nil {
			return idx, err
		}
	case "cloud":
		if m.cfg.Databases == nil {
			return idx, errors.New("database manager unavailable")
		}
		client, root, err := m.cfg.Databases.YandexStorage()
		if err != nil {
			return idx, err
		}
		if err := client.GetJSON(ctx, root+"/server/"+id+"/manifest.json", &idx); err != nil {
			return idx, err
		}
	default:
		return idx, errors.New("invalid snapshot source")
	}
	if err := validateSnapshotIndex(idx, id); err != nil {
		return idx, err
	}
	if idx.AppID != 0 {
		return idx, errors.New("expected a full server snapshot")
	}
	return idx, nil
}

func snapshotEntry(idx snapshotIndex, name string) (snapshotFile, error) {
	if !validSnapshotPath(name) {
		return snapshotFile{}, errors.New("invalid snapshot archive")
	}
	for _, f := range idx.Files {
		if f.Path == name {
			return f, nil
		}
	}
	return snapshotFile{}, errors.New("archive is not in this snapshot")
}

// Only download the selected component. Check its complete SHA-256 against
// the server index in addition to the per-part checks by DownloadArchive.
func (m *snapshotManager) withServerArchive(ctx context.Context, id, source, name string, use func(string) error) error {
	idx, err := m.serverSnapshotIndex(ctx, id, source)
	if err != nil {
		return err
	}
	item, err := snapshotEntry(idx, name)
	if err != nil {
		return err
	}
	dir := filepath.Join(snapshotRoot, id)
	if source == "cloud" {
		client, root, err := m.cfg.Databases.YandexStorage()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(snapshotRoot, 0700); err != nil {
			return err
		}
		dir, err = os.MkdirTemp(snapshotRoot, ".selective-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return err
		}
		if err := client.DownloadArchive(ctx, root+"/server/"+id+"/"+name, dst); err != nil {
			return err
		}
	}
	actual, err := snapshotFileInfo(dir, name)
	if err != nil {
		return err
	}
	if actual != item {
		return errors.New("snapshot archive failed integrity check")
	}
	return use(filepath.Join(dir, filepath.FromSlash(name)))
}

func (m *snapshotManager) restoreServerDatabase(ctx context.Context, id, source string, target int64) error {
	if m.cfg.Databases == nil {
		return errors.New("database manager unavailable")
	}
	db, err := m.cfg.Databases.Get(target)
	if err != nil {
		return err
	}
	name := "databases/" + db.Engine + "/" + db.Name + ".sql.gz"
	return m.withServerArchive(ctx, id, source, name, func(archive string) error {
		root := filepath.Join("/var/lib/open-go-panel/backups/databases", db.Engine, db.Name)
		if err := os.MkdirAll(root, 0700); err != nil {
			return err
		}
		stage, err := os.MkdirTemp(root, ".server-restore-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		link := filepath.Join(stage, "restore.sql.gz")
		if err := os.Link(archive, link); err != nil {
			return err
		}
		// Existing manager performs a safety backup and rollback.
		return m.cfg.Databases.RestoreProjectSnapshot(ctx, target, link)
	})
}

func (m *snapshotManager) createAppFilesSafety(ctx context.Context, id int64) error {
	a, err := m.cfg.Apps.Get(id)
	if err != nil {
		return err
	}
	idx := snapshotIndex{Version: 1, AppID: id, Owner: a.User, Application: a.Name, CreatedAt: time.Now().UTC()}
	idx.ID = idx.CreatedAt.Format(snapshotStamp)
	if !backupUsername.MatchString(a.User) || !snapshotSegment.MatchString(a.Name) || filepath.Clean(a.Root) != filepath.Join("/home", a.User, "apps", a.Name) {
		return errors.New("unsupported application root")
	}
	root := appSnapshotRoot(id)
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(root, ".safety-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	data, err := json.Marshal(map[string]any{"app": a, "files_only": true})
	if err != nil {
		return err
	}
	if err := writeAppSnapshotConfig(filepath.Join(dir, "config.tar.gz"), data); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0700); err != nil {
		return err
	}
	name := "files/" + a.User + ".tar.gz"
	if err := archiveSnapshotFiles(ctx, a.User, a.Root, filepath.Join(dir, name)); err != nil {
		return err
	}
	_, err = publishSnapshot(ctx, idx, dir, root, []string{"config.tar.gz", name})
	return err
}

func (m *snapshotManager) restoreServerApp(ctx context.Context, id, source string, target int64) error {
	if m.cfg.Apps == nil {
		return errors.New("application manager unavailable")
	}
	a, err := m.cfg.Apps.Get(target)
	if err != nil {
		return err
	}
	if !backupUsername.MatchString(a.User) || !snapshotSegment.MatchString(a.Name) || filepath.Clean(a.Root) != filepath.Join("/home", a.User, "apps", a.Name) {
		return errors.New("unsupported application root")
	}
	saved, err := m.snapshotApps(ctx, id, source)
	if err != nil {
		return err
	}
	for _, archived := range saved {
		if archived.User != a.User || archived.Name != a.Name {
			continue
		}
		return m.withSelectedAppArchive(ctx, id, source, archived, func(archive string) error {
			if err := m.createAppFilesSafety(ctx, target); err != nil {
				return fmt.Errorf("cannot create file safety snapshot: %w", err)
			}
			return m.cfg.Apps.RestoreSnapshotFiles(ctx, target, archive)
		})
	}
	return errors.New("application was not present in this snapshot")
}

func (m *snapshotManager) registerSelectiveSnapshotRoutes(mux *http.ServeMux, store *sessionStore, post func(string, func(*http.Request) error)) {
	post("/backup/snapshots/restore-component", func(r *http.Request) error {
		id, source, kind := r.FormValue("id"), r.FormValue("source"), r.FormValue("kind")
		target, err := strconv.ParseInt(r.FormValue("target"), 10, 64)
		if err != nil || target <= 0 || !validSnapshotID(id) || (source != "local" && source != "cloud") || r.FormValue("confirm") != "RESTORE" {
			return errors.New("select a valid component and type RESTORE")
		}
		switch kind {
		case "database":
			return m.start("Restore database from server snapshot", func(ctx context.Context) error { return m.restoreServerDatabase(ctx, id, source, target) })
		case "app":
			return m.start("Restore application files from server snapshot", func(ctx context.Context) error { return m.restoreServerApp(ctx, id, source, target) })
		default:
			return errors.New("invalid restore component")
		}
	})
	mux.Handle("GET /backup/snapshots/{id}/contents", requireAuth(store, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, source := r.PathValue("id"), r.URL.Query().Get("source")
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		idx, err := m.serverSnapshotIndex(ctx, id, source)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		saved, catalogErr := m.snapshotApps(ctx, id, source)
		content := m.renderServerComponents(idx, source, saved, catalogErr)
		if r.URL.Query().Get("fragment") == "1" && r.Header.Get("HX-Request") == "true" {
			writeHTML(w, m.cfg.Logger, 200, content)
			return
		}
		writeHTML(w, m.cfg.Logger, 200, pageHead("Snapshot contents")+"<body>"+appHeader("backup")+"<main class=\"shell\"><section class=\"panel panel-pad\"><div class=\"section-title\"><h1>Snapshot contents</h1><a class=\"secondary\" href=\"/backup\">Back to backups</a></div>"+content+"</section></main></body></html>")
	})))
	mux.Handle("GET /backup/snapshots/{id}/export-app/{app}", requireAuth(store, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			http.Error(w, "download unavailable", 503)
			return
		}
		id, source := r.PathValue("id"), r.URL.Query().Get("source")
		appID, err := strconv.ParseInt(r.PathValue("app"), 10, 64)
		if err != nil || appID <= 0 {
			http.NotFound(w, r)
			return
		}
		saved, err := m.snapshotApps(r.Context(), id, source)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		for _, a := range saved {
			if a.ID != appID {
				continue
			}
			started := false
			err := m.withSelectedAppArchive(r.Context(), id, source, a, func(path string) error {
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()
				info, err := f.Stat()
				if err != nil {
					return err
				}
				w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(path)))
				w.Header().Set("Content-Type", "application/gzip")
				w.Header().Set("Cache-Control", "no-store")
				started = true
				http.ServeContent(w, r, filepath.Base(path), info.ModTime(), f)
				return nil
			})
			if err != nil && !started {
				http.Error(w, err.Error(), 400)
			}
			return
		}
		http.NotFound(w, r)
	})))
	mux.Handle("GET /backup/snapshots/{id}/cloud-download/{file...}", requireAuth(store, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			http.Error(w, "download unavailable", 503)
			return
		}
		id, name := r.PathValue("id"), r.PathValue("file")
		started := false
		err := m.withServerArchive(r.Context(), id, "cloud", name, func(path string) error {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				return err
			}
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(name)))
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("Cache-Control", "no-store")
			started = true
			http.ServeContent(w, r, filepath.Base(name), info.ModTime(), f)
			return nil
		})
		if err != nil && !started {
			http.Error(w, err.Error(), 400)
		}
	})))
}

func (m *snapshotManager) renderServerComponents(idx snapshotIndex, source string, saved []app.App, catalogErr error) string {
	var out strings.Builder
	fmt.Fprintf(&out, "<p class=\"note\">Snapshot %s · %s. Restore only the selected component. A safety backup is created before replacing existing data.</p>", html.EscapeString(idx.ID), html.EscapeString(source))
	form := func(kind string, target int64, label string) {
		fmt.Fprintf(&out, "<details class=\"snapshot-restore\"><summary class=\"secondary\">Restore %s</summary><form method=\"post\" action=\"/backup/snapshots/restore-component\"><input type=\"hidden\" name=\"id\" value=\"%s\"><input type=\"hidden\" name=\"source\" value=\"%s\"><input type=\"hidden\" name=\"kind\" value=\"%s\"><input type=\"hidden\" name=\"target\" value=\"%d\"><label>Type RESTORE<input name=\"confirm\" required autocomplete=\"off\"></label><button class=\"danger\">Restore %s</button></form></details>", html.EscapeString(label), html.EscapeString(idx.ID), html.EscapeString(source), kind, target, html.EscapeString(label))
	}
	dbTargets := map[string]int64{}
	if m.cfg.Databases != nil {
		dbs, err := m.cfg.Databases.List()
		if err != nil {
			fmt.Fprintf(&out, "<p class=\"snapshot-error\">%s</p>", html.EscapeString(err.Error()))
		} else {
			for _, db := range dbs {
				dbTargets["databases/"+db.Engine+"/"+db.Name+".sql.gz"] = db.ID
			}
		}
	}
	out.WriteString("<h3>Database dumps and user archives</h3>")
	for _, f := range idx.Files {
		action := "download"
		if source == "cloud" {
			action = "cloud-download"
		}
		link := "/backup/snapshots/" + idx.ID + "/" + action + "/" + f.Path
		fmt.Fprintf(&out, "<div class=\"snapshot-row\"><code>%s</code><span>%s</span><a class=\"secondary\" hx-boost=\"false\" href=\"%s\">Download</a></div>", html.EscapeString(f.Path), formatBytes(uint64(f.Size)), html.EscapeString(link))
		if target := dbTargets[f.Path]; target > 0 {
			form("database", target, filepath.Base(f.Path))
		}
	}
	out.WriteString("<h3>Application files</h3><p class=\"note\">Download any archived project or restore files into the matching existing application. Database, domains and service settings are unchanged. The owner's archive is scanned without storing it on disk.</p>")
	if catalogErr != nil {
		fmt.Fprintf(&out, "<p class=\"snapshot-error\">Cannot load application catalog: %s</p>", html.EscapeString(catalogErr.Error()))
		return out.String()
	}
	targets := map[string]int64{}
	if m.cfg.Apps != nil {
		apps, err := m.cfg.Apps.List()
		if err != nil {
			fmt.Fprintf(&out, "<p class=\"snapshot-error\">%s</p>", html.EscapeString(err.Error()))
		} else {
			for _, a := range apps {
				if validArchivedApp(a) {
					targets[a.User+"/"+a.Name] = a.ID
				}
			}
		}
	}
	for _, a := range saved {
		if !validArchivedApp(a) {
			continue
		}
		if _, err := snapshotEntry(idx, "files/"+a.User+".tar.gz"); err != nil {
			continue
		}
		label := a.User + "/" + a.Name
		link := fmt.Sprintf("/backup/snapshots/%s/export-app/%d?source=%s", idx.ID, a.ID, source)
		fmt.Fprintf(&out, "<div class=\"snapshot-row\"><code>%s</code><a class=\"secondary\" hx-boost=\"false\" href=\"%s\">Download application</a></div>", html.EscapeString(label), html.EscapeString(link))
		if target := targets[label]; target > 0 {
			form("app", target, label)
		}
	}
	return out.String()
}
