package dbmanager

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bau59/open-go-panel/internal/state"
)

var (
	databaseNameRE = regexp.MustCompile("^[A-Za-z][A-Za-z0-9_]{0,62}$")
	mysqlUserRE    = regexp.MustCompile("^[A-Za-z][A-Za-z0-9_]{0,31}$")
	postgresUserRE = regexp.MustCompile("^[A-Za-z][A-Za-z0-9_]{0,62}$")
	errOperationInProgress = errors.New("another database backup, import, restore or deletion is already running")
)

type Database struct {
	ID        int64     `json:"id"`
	Engine    string    `json:"engine"`
	Name      string    `json:"name"`
	User      string    `json:"user"`
	Password  string    `json:"password"`
	CreatedAt time.Time `json:"created_at"`
}

type Attachment struct {
	AppID      int64
	DatabaseID int64
	EnvName    string
	CreatedAt  time.Time
}


type Status struct {
	MySQLInstalled    bool
	MySQLActive       bool
	PostgresInstalled bool
	PostgresActive    bool
	RedisInstalled    bool
	RedisActive       bool
}

type MySQLMetrics struct {
	Version            string
	UptimeSeconds      int64
	ThreadsConnected   int64
	MaxUsedConnections int64
	SlowQueries        int64
	Questions          int64
	BufferPoolBytes    int64
	BufferPoolUsed     int64
}

type PostgresMetrics struct {
	Version         string
	UptimeSeconds   int64
	Connections     int64
	Databases       int64
	TotalBytes      int64
}

type DatabaseSize struct {
	Name  string
	Bytes int64
}

type Backup struct {
	Engine    string
	Database  string
	Path      string
	Size      int64
	CreatedAt time.Time
}

type BackupSchedule struct {
	Enabled bool
	HourUTC int
	Keep    int
}



type Manager struct {
	mu              sync.Mutex
	operationMu     sync.Mutex
	importMu        sync.Mutex
	importTask      RemoteImportTask
	store           *state.Store
	legacyStateFile string
	mysqlConfigFile string
	offsiteConfigFile string
	backupTaskMu sync.Mutex
	backupTask BackupTask
	backupWorkerCtx context.Context
}

func New(store *state.Store, legacyStateFile string) *Manager {
	return &Manager{
		store:           store,
		legacyStateFile: legacyStateFile,
		mysqlConfigFile: "/etc/mysql/mysql.conf.d/99-open-go-panel.cnf",
		offsiteConfigFile: "/var/lib/open-go-panel/secrets/db-rclone.conf",
	}
}

func (m *Manager) Status(ctx context.Context) Status {
	_, mysqlErr := exec.LookPath("mysql")
	_, psqlErr := exec.LookPath("psql")
	_, redisErr := exec.LookPath("redis-server")
	return Status{
		MySQLInstalled:    mysqlErr == nil,
		MySQLActive:       serviceActive(ctx, "mysql.service"),
		PostgresInstalled: psqlErr == nil,
		PostgresActive:    serviceActive(ctx, "postgresql.service"),
		RedisInstalled:    redisErr == nil,
		RedisActive:       serviceActive(ctx, "redis-server.service"),
	}
}


func (m *Manager) MySQLConfig() (string, error) {
	data, err := os.ReadFile(m.mysqlConfigFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read MySQL config: %w", err)
	}
	return string(data), nil
}

func (m *Manager) RecommendedMySQLConfig(memoryTotal uint64, cpus int) string {
	const gib = uint64(1024 * 1024 * 1024)
	bufferPool := "256M"
	tmpSize := "32M"
	maxConnections := 100
	threadCache := 32

	switch {
	case memoryTotal >= 16*gib:
		bufferPool = "4G"
		tmpSize = "128M"
		maxConnections = 300
		threadCache = 100
	case memoryTotal >= 8*gib:
		bufferPool = "2G"
		tmpSize = "64M"
		maxConnections = 250
		threadCache = 80
	case memoryTotal >= 4*gib:
		bufferPool = "1G"
		tmpSize = "64M"
		maxConnections = 200
		threadCache = 64
	case memoryTotal >= 2*gib:
		bufferPool = "512M"
		tmpSize = "32M"
		maxConnections = 150
		threadCache = 48
	}
	if cpus <= 1 && maxConnections > 100 {
		maxConnections = 100
	}

	return fmt.Sprintf(`# Managed by Open Go Panel
# Conservative shared-server preset. Review before applying.
[mysqld]
bind-address = 127.0.0.1

# InnoDB
innodb_buffer_pool_size = %s
innodb_flush_method = O_DIRECT
innodb_flush_log_at_trx_commit = 1

# Connections and caches
max_connections = %d
thread_cache_size = %d
table_open_cache = 2000
table_definition_cache = 1400

# Temporary tables
tmp_table_size = %s
max_heap_table_size = %s

# Safety / diagnostics
max_allowed_packet = 64M
slow_query_log = ON
long_query_time = 1
log_queries_not_using_indexes = OFF
`, bufferPool, maxConnections, threadCache, tmpSize, tmpSize)
}

func (m *Manager) ApplyMySQLConfig(ctx context.Context, config string) error {
	if _, err := exec.LookPath("mysqld"); err != nil {
		return errors.New("MySQL server is not installed")
	}
	config = strings.TrimSpace(config)
	if config == "" {
		return errors.New("MySQL config cannot be empty")
	}
	if !strings.Contains(config, "[mysqld]") {
		return errors.New("MySQL config must contain [mysqld]")
	}
	config += "\n"

	if err := os.MkdirAll(filepath.Dir(m.mysqlConfigFile), 0755); err != nil {
		return fmt.Errorf("create MySQL config directory: %w", err)
	}

	var previous []byte
	hadPrevious := false
	if data, err := os.ReadFile(m.mysqlConfigFile); err == nil {
		previous = data
		hadPrevious = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(m.mysqlConfigFile), ".open-go-panel-mysql-*.cnf")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.WriteString(config); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, m.mysqlConfigFile); err != nil {
		return err
	}

	restore := func() {
		if hadPrevious {
			_ = os.WriteFile(m.mysqlConfigFile, previous, 0644)
		} else {
			_ = os.Remove(m.mysqlConfigFile)
		}
	}

	if out, err := exec.CommandContext(ctx, "mysqld", "--validate-config").CombinedOutput(); err != nil {
		restore()
		return fmt.Errorf("invalid MySQL config: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "restart", "mysql.service").CombinedOutput(); err != nil {
		restore()
		_ = exec.CommandContext(ctx, "systemctl", "restart", "mysql.service").Run()
		return fmt.Errorf("restart MySQL: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *Manager) Install(ctx context.Context, engine string) error {
	switch engine {
	case "mysql":
		if err := run(ctx, "", "apt-get", "update"); err != nil { return err }
		if err := run(ctx, "", "apt-get", "install", "-y", "mysql-server"); err != nil { return err }
		return run(ctx, "", "systemctl", "enable", "--now", "mysql.service")
	case "postgres":
		if err := run(ctx, "", "apt-get", "update"); err != nil { return err }
		if err := run(ctx, "", "apt-get", "install", "-y", "postgresql", "postgresql-contrib"); err != nil { return err }
		return run(ctx, "", "systemctl", "enable", "--now", "postgresql.service")
	case "redis":
		if err := run(ctx, "", "apt-get", "update"); err != nil { return err }
		if err := run(ctx, "", "apt-get", "install", "-y", "redis-server", "redis-tools"); err != nil { return err }
		return run(ctx, "", "systemctl", "enable", "--now", "redis-server.service")
	default:
		return errors.New("unsupported database engine")
	}
}

func (m *Manager) RestartEngine(ctx context.Context, engine string) error {
	var service string
	switch strings.TrimSpace(engine) {
	case "mysql":
		service = "mysql.service"
	case "postgres":
		service = "postgresql.service"
	case "redis":
		service = "redis-server.service"
	default:
		return errors.New("unsupported database engine")
	}
	out, err := exec.CommandContext(ctx, "systemctl", "restart", service).CombinedOutput()
	if err != nil {
		return fmt.Errorf("restart %s: %w: %s", engine, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *Manager) List() ([]Database, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items, err := m.load()
	if err != nil { return nil, err }
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}

func (m *Manager) Get(id int64) (Database, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items, err := m.load()
	if err != nil { return Database{}, err }
	for _, item := range items {
		if item.ID == id {
			return item, nil
		}
	}
	return Database{}, fmt.Errorf("database %d not found", id)
}

func (m *Manager) Attach(appID, databaseID int64, envName string) error {
	envName = strings.TrimSpace(envName)
	if appID <= 0 || databaseID <= 0 || envName == "" {
		return errors.New("invalid database attachment")
	}
	_, err := m.store.DB().Exec(`
		INSERT INTO app_databases(app_id, database_id, env_name, created_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(app_id, env_name) DO UPDATE SET
			database_id=excluded.database_id,
			created_at=excluded.created_at
	`, appID, databaseID, envName, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("save database attachment: %w", err)
	}
	return nil
}

func (m *Manager) Detach(appID int64, envName string) error {
	envName = strings.TrimSpace(envName)
	if appID <= 0 || envName == "" {
		return errors.New("invalid database attachment")
	}
	_, err := m.store.DB().Exec(
		`DELETE FROM app_databases WHERE app_id = ? AND env_name = ?`,
		appID, envName,
	)
	if err != nil {
		return fmt.Errorf("delete database attachment: %w", err)
	}
	return nil
}

func (m *Manager) AttachmentsForApp(appID int64) ([]Attachment, error) {
	rows, err := m.store.DB().Query(`
		SELECT app_id, database_id, env_name, created_at
		FROM app_databases
		WHERE app_id = ?
		ORDER BY env_name
	`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []Attachment
	for rows.Next() {
		var item Attachment
		var createdAt string
		if err := rows.Scan(&item.AppID, &item.DatabaseID, &item.EnvName, &createdAt); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339Nano, createdAt); err == nil {
			item.CreatedAt = t
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (m *Manager) AttachmentsForDatabase(databaseID int64) ([]Attachment, error) {
	rows, err := m.store.DB().Query(`
		SELECT app_id, database_id, env_name, created_at
		FROM app_databases
		WHERE database_id = ?
		ORDER BY app_id, env_name
	`, databaseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []Attachment
	for rows.Next() {
		var item Attachment
		var createdAt string
		if err := rows.Scan(&item.AppID, &item.DatabaseID, &item.EnvName, &createdAt); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339Nano, createdAt); err == nil {
			item.CreatedAt = t
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (m *Manager) BackupSchedule() BackupSchedule {
	schedule := BackupSchedule{Enabled: false, HourUTC: 2, Keep: 7}
	rows, err := m.store.DB().Query(`
		SELECT key, value FROM settings
		WHERE key IN ('db.backup_enabled','db.backup_hour_utc','db.backup_keep')
	`)
	if err != nil {
		return schedule
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if rows.Scan(&key, &value) != nil {
			continue
		}
		switch key {
		case "db.backup_enabled":
			schedule.Enabled = value == "1"
		case "db.backup_hour_utc":
			if v, err := strconv.Atoi(value); err == nil && v >= 0 && v <= 23 {
				schedule.HourUTC = v
			}
		case "db.backup_keep":
			if v, err := strconv.Atoi(value); err == nil && v >= 1 && v <= 100 {
				schedule.Keep = v
			}
		}
	}
	return schedule
}

func (m *Manager) SetBackupSchedule(enabled bool, hourUTC, keep int) error {
	if hourUTC < 0 || hourUTC > 23 {
		return errors.New("backup hour must be between 0 and 23 UTC")
	}
	if keep < 1 || keep > 100 {
		return errors.New("backup retention must be between 1 and 100 copies")
	}
	tx, err := m.store.DB().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	values := map[string]string{
		"db.backup_enabled":  "0",
		"db.backup_hour_utc": strconv.Itoa(hourUTC),
		"db.backup_keep":     strconv.Itoa(keep),
	}
	if enabled {
		values["db.backup_enabled"] = "1"
	}
	for key, value := range values {
		if _, err := tx.Exec(`
			INSERT INTO settings(key, value) VALUES(?, ?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value
		`, key, value); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (m *Manager) BackupAll(ctx context.Context, keep int) error {
    items, err := m.List()
    if err != nil { return err }
    // A failed database must not force repeated multi-gigabyte dumps of
    // databases already backed up successfully earlier on the same day.
    today := time.Now().UTC().Format("2006-01-02")
    var errs []string
    for _, item := range items {
        key := fmt.Sprintf("db.backup_done.%d", item.ID)
        if last, _, readErr := m.store.Setting(key); readErr == nil && last == today {
            continue
        }
        if _, err := m.Backup(ctx, item.ID); err != nil {
            errs = append(errs, item.Name+": "+err.Error())
            continue
        }
        if err := m.PruneBackups(item.ID, keep); err != nil {
            errs = append(errs, item.Name+" prune: "+err.Error())
            continue
        }
        if err := m.store.SetSetting(key, today); err != nil {
            errs = append(errs, item.Name+" mark completed: "+err.Error())
        }
    }
    if len(errs) > 0 { return errors.New(strings.Join(errs, "; ")) }
    return nil
}
func (m *Manager) RunScheduledBackupIfDue(ctx context.Context, now time.Time) (bool, error) {
	schedule := m.BackupSchedule()
	if !schedule.Enabled {
		return false, nil
	}
	now = now.UTC()
	if now.Hour() < schedule.HourUTC {
		return false, nil
	}
	today := now.Format("2006-01-02")
	var last string
	err := m.store.DB().QueryRow(`SELECT value FROM settings WHERE key = 'db.backup_last_date'`).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if last == today {
		return false, nil
	}
	if err := m.runScheduledTask(ctx, "local", "Scheduled local SQL backups", func(ctx context.Context) error {
        return m.BackupAll(ctx, schedule.Keep)
    }); err != nil {
		return false, err
	}
	if _, err := m.store.DB().Exec(`
		INSERT INTO settings(key, value) VALUES('db.backup_last_date', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value
	`, today); err != nil {
		return true, err
	}
	return true, nil
}


func (m *Manager) PostgresMetrics(ctx context.Context) (PostgresMetrics, error) {
	if _, err := exec.LookPath("psql"); err != nil {
		return PostgresMetrics{}, errors.New("PostgreSQL is not installed")
	}
	query := "SELECT current_setting('server_version'), EXTRACT(EPOCH FROM (now() - pg_postmaster_start_time()))::bigint, (SELECT count(*) FROM pg_stat_activity), (SELECT count(*) FROM pg_database WHERE datistemplate = false), COALESCE((SELECT sum(pg_database_size(datname)) FROM pg_database WHERE datistemplate = false),0);"
	out, err := exec.CommandContext(ctx, "runuser", "-u", "postgres", "--", "psql", "-At", "-F", "	", "-d", "postgres", "-c", query).CombinedOutput()
	if err != nil {
		return PostgresMetrics{}, fmt.Errorf("read PostgreSQL metrics: %w: %s", err, strings.TrimSpace(string(out)))
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "	")
	if len(fields) < 5 {
		return PostgresMetrics{}, fmt.Errorf("unexpected PostgreSQL metrics output")
	}
	parse := func(value string) int64 {
		n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return n
	}
	return PostgresMetrics{
		Version:       strings.TrimSpace(fields[0]),
		UptimeSeconds: parse(fields[1]),
		Connections:   parse(fields[2]),
		Databases:     parse(fields[3]),
		TotalBytes:    parse(fields[4]),
	}, nil
}

func (m *Manager) MySQLMetrics(ctx context.Context) (MySQLMetrics, error) {
	if _, err := exec.LookPath("mysql"); err != nil {
		return MySQLMetrics{}, errors.New("MySQL is not installed")
	}

	var metrics MySQLMetrics
	query := `
SELECT @@version;
SHOW GLOBAL STATUS WHERE Variable_name IN ('Uptime','Threads_connected','Max_used_connections','Slow_queries','Questions','Innodb_buffer_pool_pages_total','Innodb_buffer_pool_pages_free','Innodb_page_size');
`
	out, err := exec.CommandContext(ctx, "mysql", "--batch", "--skip-column-names", "--protocol=socket", "-uroot", "-e", query).CombinedOutput()
	if err != nil {
		return metrics, fmt.Errorf("read MySQL metrics: %w: %s", err, strings.TrimSpace(string(out)))
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return metrics, nil
	}
	metrics.Version = strings.TrimSpace(lines[0])
	values := map[string]int64{}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		v, _ := strconv.ParseInt(fields[1], 10, 64)
		values[fields[0]] = v
	}
	metrics.UptimeSeconds = values["Uptime"]
	metrics.ThreadsConnected = values["Threads_connected"]
	metrics.MaxUsedConnections = values["Max_used_connections"]
	metrics.SlowQueries = values["Slow_queries"]
	metrics.Questions = values["Questions"]
	pageSize := values["Innodb_page_size"]
	totalPages := values["Innodb_buffer_pool_pages_total"]
	freePages := values["Innodb_buffer_pool_pages_free"]
	metrics.BufferPoolBytes = totalPages * pageSize
	metrics.BufferPoolUsed = (totalPages - freePages) * pageSize
	return metrics, nil
}

func (m *Manager) MySQLDatabaseSizes(ctx context.Context) ([]DatabaseSize, error) {
	query := `
SELECT table_schema, COALESCE(SUM(data_length + index_length),0)
FROM information_schema.tables
WHERE table_schema NOT IN ('mysql','information_schema','performance_schema','sys')
GROUP BY table_schema
ORDER BY table_schema;
`
	out, err := exec.CommandContext(ctx, "mysql", "--batch", "--skip-column-names", "--protocol=socket", "-uroot", "-e", query).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("read MySQL database sizes: %w: %s", err, strings.TrimSpace(string(out)))
	}
	var sizes []DatabaseSize
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		size, _ := strconv.ParseInt(fields[1], 10, 64)
		sizes = append(sizes, DatabaseSize{Name: fields[0], Bytes: size})
	}
	return sizes, nil
}

func (m *Manager) PostgresDatabaseSizes(ctx context.Context) ([]DatabaseSize, error) {
	query := "SELECT datname, pg_database_size(datname) FROM pg_database WHERE datistemplate = false ORDER BY datname;"
	out, err := exec.CommandContext(ctx, "runuser", "-u", "postgres", "--", "psql", "-At", "-F", "\t", "-d", "postgres", "-c", query).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("read PostgreSQL database sizes: %w: %s", err, strings.TrimSpace(string(out)))
	}
	var sizes []DatabaseSize
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 2 {
			continue
		}
		size, _ := strconv.ParseInt(strings.TrimSpace(fields[1]), 10, 64)
		sizes = append(sizes, DatabaseSize{Name: strings.TrimSpace(fields[0]), Bytes: size})
	}
	return sizes, nil
}

func (m *Manager) Backup(ctx context.Context, id int64) (Backup, error) {
	if !m.operationMu.TryLock() {
		return Backup{}, errOperationInProgress
	}
	defer m.operationMu.Unlock()
	return m.backupUnlocked(ctx, id)
}

func (m *Manager) backupUnlocked(ctx context.Context, id int64) (Backup, error) {
	item, err := m.Get(id)
	if err != nil {
		return Backup{}, err
	}
	root := filepath.Join("/var/lib/open-go-panel/backups/databases", item.Engine, item.Name)
	return m.backupToUnlocked(ctx,item,root)
}

// BackupTo creates a fresh SQL dump in a caller-owned private staging
// directory without changing the independent local database history.
func (m *Manager) BackupTo(ctx context.Context,id int64,root string)(Backup,error){
	if !m.operationMu.TryLock(){return Backup{},errOperationInProgress}
	defer m.operationMu.Unlock()
	item,err:=m.Get(id)
	if err!=nil{return Backup{},err}
	return m.backupToUnlocked(ctx,item,root)
}

func (m *Manager) backupToUnlocked(ctx context.Context,item Database,root string)(Backup,error){
	if err := os.MkdirAll(root, 0700); err != nil {
		return Backup{}, fmt.Errorf("create backup directory: %w", err)
	}


	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	path, err := writeGzipBackup(root, stamp, func(dst io.Writer) error {
		return dumpDatabase(ctx, item, dst)
	})
	if err != nil {
		return Backup{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return Backup{}, err
	}
	return Backup{Engine: item.Engine, Database: item.Name, Path: path, Size: info.Size(), CreatedAt: info.ModTime().UTC()}, nil
}

// BackupStream writes a compressed SQL dump without creating a local archive.
func (m *Manager) BackupStream(ctx context.Context, id int64, dst io.Writer) error {
    if !m.operationMu.TryLock() { return errOperationInProgress }
    defer m.operationMu.Unlock()
    item, err := m.Get(id)
    if err != nil { return err }
    return compressedDatabaseDump(ctx, item, dst)
}

func compressedDatabaseDump(ctx context.Context, item Database, dst io.Writer) error {
    gz := gzip.NewWriter(dst)
    if err := dumpDatabase(ctx, item, gz); err != nil { return err }
    return gz.Close()
}

func dumpDatabase(ctx context.Context, item Database, dst io.Writer) error {
	var cmd *exec.Cmd
	switch item.Engine {
	case "mysql":
		cmd = exec.CommandContext(ctx, "mysqldump", "--protocol=socket", "-uroot", "--single-transaction", "--quick", "--routines", "--triggers", "--events", item.Name)
	case "postgres":
		cmd = exec.CommandContext(ctx, "runuser", "-u", "postgres", "--", "pg_dump", "--clean", "--if-exists", "--no-owner", "--no-privileges", item.Name)
	default:
		return errors.New("unsupported database engine")
	}

		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		var stderr limitedOutput
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			return err
		}
		if _, err := io.Copy(dst, stdout); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return fmt.Errorf("write backup: %w", err)
		}
		if err := cmd.Wait(); err != nil {
			return fmt.Errorf("database backup failed: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil
}

// writeGzipBackup only publishes a completed, flushed dump as a visible .sql.gz.
// Temporary files are ignored by the backup listing and removed after errors.
func writeGzipBackup(root, stamp string, fill func(io.Writer) error) (string, error) {
	tmp, err := os.CreateTemp(root, "."+stamp+"-*.partial")
	if err != nil {
		return "", fmt.Errorf("create temporary backup: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	defer tmp.Close()

	gz := gzip.NewWriter(tmp)
	if err := fill(gz); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", fmt.Errorf("finish backup gzip stream: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("sync backup file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close backup file: %w", err)
	}

	path := filepath.Join(root, stamp+".sql.gz")
	if err := os.Rename(tmpPath, path); err != nil {
		return "", fmt.Errorf("publish backup file: %w", err)
	}
	return path, nil
}

func (m *Manager) BackupFile(id int64, path string) (string, error) {
	item, err := m.Get(id)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(path)
	root := filepath.Join("/var/lib/open-go-panel/backups/databases", item.Engine, item.Name)
	rel, err := filepath.Rel(root, clean)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", errors.New("backup path is outside the managed backup directory")
	}
	if !strings.HasSuffix(clean, ".sql.gz") {
		return "", errors.New("invalid backup file")
	}
	info, err := os.Stat(clean)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("backup is not a regular file")
	}
	return clean, nil
}

// Restore creates a safety snapshot before touching the target database.
// The operation lock also protects the snapshot and rollback from concurrent imports.
func (m *Manager) Restore(ctx context.Context, id int64, path string) error {
	return m.restoreWithSafety(ctx,id,path,false)
}

// RestoreProjectSnapshot replaces a managed database with a verified project
// dump. The existing database is backed up before resetting it.
func (m *Manager) RestoreProjectSnapshot(ctx context.Context,id int64,path string)error{
	return m.restoreWithSafety(ctx,id,path,true)
}

func (m *Manager) restoreWithSafety(ctx context.Context, id int64, path string, replace bool) error {
	if !m.operationMu.TryLock() {
		return errOperationInProgress
	}
	defer m.operationMu.Unlock()

	clean, err := m.BackupFile(id, path)
	if err != nil {
		return err
	}
	if err := validateCompressedBackup(clean); err != nil {
		return fmt.Errorf("refuse to restore invalid backup: %w", err)
	}

	safety, err := m.backupUnlocked(ctx, id)
	if err != nil {
		return fmt.Errorf("refuse to restore without a safety backup: %w", err)
	}

	restoreErr:=func()error{
		if replace{
			target,err:=m.Get(id);if err!=nil{return err}
			if err:=resetLocalDatabase(ctx,target);err!=nil{return err}
		}
		return m.restoreUnlocked(ctx,id,clean)
	}()
	if err := restoreErr; err != nil {
		target, getErr := m.Get(id)
		if getErr != nil {
			return fmt.Errorf("restore failed: %w; safety backup at %s; lookup for rollback failed: %v", err, safety.Path, getErr)
		}
		recoveryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if rollbackErr := m.resetAndRestoreFromSafety(recoveryCtx, target, safety.Path); rollbackErr != nil {
			return fmt.Errorf("restore failed: %w; rollback also failed: %v; safety backup at %s", err, rollbackErr, safety.Path)
		}
		return fmt.Errorf("restore failed: %w; database recovered from safety backup %s", err, safety.Path)
	}
	return nil
}

// validateCompressedBackup checks the entire gzip stream and checksum before
// any destructive SQL operation. A readable header alone is not sufficient.
func validateCompressedBackup(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()
	count, err := io.Copy(io.Discard, gz)
	if err != nil {
		return fmt.Errorf("read compressed SQL: %w", err)
	}
	if count == 0 {
		return errors.New("backup contains no SQL")
	}
	return nil
}

func (m *Manager) resetAndRestoreFromSafety(ctx context.Context, target Database, backupPath string) error {
	if err := resetLocalDatabase(ctx, target); err != nil {
		return fmt.Errorf("reset database for safety rollback: %w", err)
	}
	if err := m.restoreUnlocked(ctx, target.ID, backupPath); err != nil {
		return fmt.Errorf("restore safety backup: %w", err)
	}
	return nil
}

func (m *Manager) restoreUnlocked(ctx context.Context, id int64, path string) error {
	item, err := m.Get(id)
	if err != nil {
		return err
	}
	clean, err := m.BackupFile(id, path)
	if err != nil {
		return err
	}

	file, err := os.Open(clean)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("open compressed backup: %w", err)
	}
	defer gz.Close()

	var cmd *exec.Cmd
	switch item.Engine {
	case "mysql":
		cmd = exec.CommandContext(ctx, "mysql", "--protocol=socket", "-uroot", item.Name)
	case "postgres":
		cmd = exec.CommandContext(ctx, "runuser", "-u", "postgres", "--", "psql", "-v", "ON_ERROR_STOP=1", "-d", item.Name)
	default:
		return errors.New("unsupported database engine")
	}
	cmd.Stdin = gz
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("restore database: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *Manager) Backups(id int64) ([]Backup, error) {
	item, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	root := filepath.Join("/var/lib/open-go-panel/backups/databases", item.Engine, item.Name)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var backups []Backup
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql.gz") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, Backup{
			Engine: item.Engine, Database: item.Name,
			Path: filepath.Join(root, entry.Name()),
			Size: info.Size(), CreatedAt: info.ModTime().UTC(),
		})
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].CreatedAt.After(backups[j].CreatedAt) })
	return backups, nil
}

// DeleteBackup removes only a validated, managed backup file. It never touches the database.
func (m *Manager) DeleteBackup(id int64, path string) error {
	if !m.operationMu.TryLock() {
		return errOperationInProgress
	}
	defer m.operationMu.Unlock()
	clean, err := m.BackupFile(id, path)
	if err != nil {
		return err
	}
	return os.Remove(clean)
}

func (m *Manager) PruneBackups(id int64, keep int) error {
	if keep < 1 {
		return errors.New("backup retention must keep at least one backup")
	}
	if !m.operationMu.TryLock() {
		return errOperationInProgress
	}
	defer m.operationMu.Unlock()
	backups, err := m.Backups(id)
	if err != nil {
		return err
	}
	for _, backup := range backupPruneCandidates(backups, keep) {
		if err := os.Remove(backup.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func backupPruneCandidates(backups []Backup, keep int) []Backup {
	if len(backups) <= keep {
		return nil
	}
	return backups[keep:]
}

func (m *Manager) Create(ctx context.Context, engine, name, username string) (Database, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	engine = strings.TrimSpace(engine)
	name = strings.TrimSpace(name)
	username = strings.TrimSpace(username)

	if !databaseNameRE.MatchString(name) {
		return Database{}, errors.New("database name must contain only letters, digits and underscore")
	}
	if username == "" {
		username = "ogp_" + strings.ToLower(name)
		limit := 63
		if engine == "mysql" {
			limit = 32
		}
		if len(username) > limit {
			username = username[:limit]
		}
	}
	userRE := postgresUserRE
	if engine == "mysql" {
		userRE = mysqlUserRE
	}
	if !userRE.MatchString(username) {
		if engine == "mysql" {
			return Database{}, errors.New("MySQL user must be 1-32 characters and contain only letters, digits and underscore")
		}
		return Database{}, errors.New("PostgreSQL user must contain only letters, digits and underscore")
	}

	items, err := m.load()
	if err != nil { return Database{}, err }
	for _, item := range items {
		if item.Engine == engine && item.Name == name {
			return Database{}, fmt.Errorf("database %q already exists in Open Go Panel", name)
		}
	}

	password, err := randomPassword()
	if err != nil { return Database{}, err }

	switch engine {
	case "mysql":
		if _, err := exec.LookPath("mysql"); err != nil {
			return Database{}, errors.New("MySQL is not installed")
		}
		sql := fmt.Sprintf(
			"CREATE DATABASE `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci; CREATE USER '%s'@'localhost' IDENTIFIED BY '%s'; GRANT ALL PRIVILEGES ON `%s`.* TO '%s'@'localhost'; FLUSH PRIVILEGES;",
			name, username, sqlString(password), name, username,
		)
		if err := run(ctx, sql, "mysql", "--protocol=socket", "-uroot"); err != nil {
			return Database{}, err
		}
	case "postgres":
		if _, err := exec.LookPath("psql"); err != nil {
			return Database{}, errors.New("PostgreSQL is not installed")
		}
		roleSQL := fmt.Sprintf("CREATE ROLE \"%s\" LOGIN PASSWORD '%s';", username, sqlString(password))
		if err := run(ctx, roleSQL, "runuser", "-u", "postgres", "--", "psql", "-v", "ON_ERROR_STOP=1", "-d", "postgres"); err != nil {
			return Database{}, err
		}
		createSQL := fmt.Sprintf("CREATE DATABASE \"%s\" OWNER \"%s\";", name, username)
		if err := run(ctx, createSQL, "runuser", "-u", "postgres", "--", "psql", "-v", "ON_ERROR_STOP=1", "-d", "postgres"); err != nil {
			_ = run(ctx, fmt.Sprintf("DROP ROLE IF EXISTS \"%s\";", username), "runuser", "-u", "postgres", "--", "psql", "-d", "postgres")
			return Database{}, err
		}
	default:
		return Database{}, errors.New("unsupported database engine")
	}

	item := Database{
		ID: nextID(items), Engine: engine, Name: name, User: username,
		Password: password, CreatedAt: time.Now().UTC(),
	}
	items = append(items, item)
	if err := m.save(items); err != nil {
		return Database{}, err
	}
	return item, nil
}

func (m *Manager) Delete(ctx context.Context, id int64) error {
	if !m.operationMu.TryLock() {
		return errOperationInProgress
	}
	defer m.operationMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()

	items, err := m.load()
	if err != nil { return err }

	idx := -1
	var item Database
	for i := range items {
		if items[i].ID == id {
			idx, item = i, items[i]
			break
		}
	}
	if idx == -1 { return fmt.Errorf("database %d not found", id) }

	attachments, err := m.AttachmentsForDatabase(id)
	if err != nil {
		return fmt.Errorf("check database attachments: %w", err)
	}
	if len(attachments) > 0 {
		return fmt.Errorf("database %q is attached to %d app environment variable(s); detach it first", item.Name, len(attachments))
	}

	switch item.Engine {
	case "mysql":
		sql := fmt.Sprintf(
			"DROP DATABASE IF EXISTS `%s`; DROP USER IF EXISTS '%s'@'localhost'; FLUSH PRIVILEGES;",
			item.Name, item.User,
		)
		if err := run(ctx, sql, "mysql", "--protocol=socket", "-uroot"); err != nil { return err }
	case "postgres":
		sql := fmt.Sprintf(
			"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname='%s' AND pid <> pg_backend_pid(); DROP DATABASE IF EXISTS \"%s\"; DROP ROLE IF EXISTS \"%s\";",
			sqlString(item.Name), item.Name, item.User,
		)
		if err := run(ctx, sql, "runuser", "-u", "postgres", "--", "psql", "-v", "ON_ERROR_STOP=1", "-d", "postgres"); err != nil { return err }
	default:
		return errors.New("unsupported database engine")
	}

	items = append(items[:idx], items[idx+1:]...)
	return m.save(items)
}

func (d Database) DSN() string {
	switch d.Engine {
	case "mysql":
		return fmt.Sprintf("%s:%s@tcp(127.0.0.1:3306)/%s", d.User, d.Password, d.Name)
	case "postgres":
		return fmt.Sprintf("postgres://%s:%s@127.0.0.1:5432/%s?sslmode=disable", d.User, d.Password, d.Name)
	default:
		return ""
	}
}

func randomPassword() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil { return "", err }
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func sqlString(v string) string {
	return strings.ReplaceAll(v, "'", "''")
}

func serviceActive(ctx context.Context, name string) bool {
	return exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", name).Run() == nil
}

func run(ctx context.Context, stdin, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func nextID(items []Database) int64 {
	var max int64
	for _, item := range items {
		if item.ID > max { max = item.ID }
	}
	return max + 1
}

func (m *Manager) load() ([]Database, error) {
	rows, err := m.store.DB().Query(`
		SELECT id, engine, name, username, password, created_at
		FROM databases
		ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("query databases state: %w", err)
	}
	defer rows.Close()

	var items []Database
	for rows.Next() {
		var item Database
		var createdAt string
		if err := rows.Scan(&item.ID, &item.Engine, &item.Name, &item.User, &item.Password, &createdAt); err != nil {
			return nil, fmt.Errorf("scan database state: %w", err)
		}
		if createdAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, createdAt); err == nil {
				item.CreatedAt = t
			}
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate databases state: %w", err)
	}

	if len(items) > 0 {
		if _, done, err := m.store.Setting("migration.databases_json_done"); err != nil {
			return nil, err
		} else if !done {
			if err := m.store.SetSetting("migration.databases_json_done", "1"); err != nil {
				return nil, fmt.Errorf("mark database migration complete: %w", err)
			}
		}
	}
	if len(items) == 0 {
		if _, done, err := m.store.Setting("migration.databases_json_done"); err != nil {
			return nil, err
		} else if !done {
			legacy, err := m.loadLegacy()
			if err != nil {
				return nil, err
			}
			if len(legacy) > 0 {
				if err := m.save(legacy); err != nil {
					return nil, fmt.Errorf("migrate legacy databases state: %w", err)
				}
				items = legacy
			}
			if err := m.store.SetSetting("migration.databases_json_done", "1"); err != nil {
				return nil, fmt.Errorf("mark database migration complete: %w", err)
			}
		}
	}

	return items, nil
}

func (m *Manager) loadLegacy() ([]Database, error) {
	data, err := os.ReadFile(m.legacyStateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}
	var items []Database
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func (m *Manager) save(items []Database) error {
	tx, err := m.store.DB().Begin()
	if err != nil {
		return fmt.Errorf("begin databases state transaction: %w", err)
	}
	defer tx.Rollback()

	keep := make(map[int64]struct{}, len(items))
	for _, item := range items {
		createdAt := item.CreatedAt.UTC().Format(time.RFC3339Nano)
		if item.CreatedAt.IsZero() {
			createdAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		if _, err := tx.Exec(`
			INSERT INTO databases(id, engine, name, username, password, created_at)
			VALUES(?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				engine=excluded.engine,
				name=excluded.name,
				username=excluded.username,
				password=excluded.password,
				created_at=excluded.created_at
		`, item.ID, item.Engine, item.Name, item.User, item.Password, createdAt); err != nil {
			return fmt.Errorf("save database %d state: %w", item.ID, err)
		}
		keep[item.ID] = struct{}{}
	}

	rows, err := tx.Query(`SELECT id FROM databases`)
	if err != nil {
		return fmt.Errorf("query existing database ids: %w", err)
	}
	var stale []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if _, ok := keep[id]; !ok {
			stale = append(stale, id)
		}
	}
	rows.Close()
	for _, id := range stale {
		if _, err := tx.Exec(`DELETE FROM databases WHERE id = ?`, id); err != nil {
			return fmt.Errorf("delete stale database %d state: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit databases state: %w", err)
	}
	return nil
}
