package phpfpm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const legacyMySQLSocket = "/run/mysqld/mysqld.sock"

type legacySocketContainer struct {
	ID string `json:"Id"`
	Name string
	Config struct {
		Labels map[string]string
	}
	State struct {
		Running bool
		Pid int
		Paused bool
		Restarting bool
	}
	Mounts []struct {
		Type string
		Source string
		Destination string
	}
}

func (c legacySocketContainer) eligible() bool {
	id, err := strconv.ParseInt(c.Config.Labels["org.open-go-panel.php-app-id"], 10, 64)
	if err != nil || id <= 0 || c.ID == "" ||
		c.Name != "/"+LegacyContainerName(id) ||
		c.Config.Labels["org.open-go-panel.managed-runtime"] != "php74" ||
		!c.State.Running || c.State.Paused || c.State.Restarting || c.State.Pid <= 0 {
		return false
	}
	for _, m := range c.Mounts {
		if m.Type == "bind" && m.Source == "/run/mysqld" && m.Destination == "/run/mysqld" {
			return true
		}
	}
	return false
}

func sameLegacySocket(host os.FileInfo, path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode()&os.ModeSocket != 0 && os.SameFile(host, info), nil
}

func (c legacySocketContainer) socketPath() string {
	return filepath.Join("/proc", strconv.Itoa(c.State.Pid), "root", legacyMySQLSocket)
}

func inspectLegacySocketContainer(ctx context.Context, id string) (legacySocketContainer, error) {
	var c legacySocketContainer
	output, err := dockerOutput(ctx, "container", "inspect", id)
	if err != nil {
		return c, err
	}
	var items []legacySocketContainer
	if err := json.Unmarshal([]byte(output), &items); err != nil {
		return c, err
	}
	if len(items) != 1 {
		return c, errors.New("unexpected Docker inspect result")
	}
	return items[0], nil
}

// WatchLegacyMySQLSocket repairs stale bind mounts after either a panel or
// external MySQL restart. It never creates containers or starts stopped sites.
func WatchLegacyMySQLSocket(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		checkCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		if err := reconcileLegacyMySQLSockets(checkCtx, logger); err != nil && ctx.Err() == nil {
			logger.Warn("PHP 7.4 MySQL socket check failed", "err", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func reconcileLegacyMySQLSockets(ctx context.Context, logger *slog.Logger) error {
	host, err := os.Stat(legacyMySQLSocket)
	if errors.Is(err, os.ErrNotExist) {
		return nil // MySQL not installed, stopped or starting.
	}
	if err != nil {
		return err
	}
	if host.Mode()&os.ModeSocket == 0 {
		return nil
	}
	if _, err := os.Stat("/run/docker.sock"); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	ids, err := dockerOutput(ctx, "ps", "-q", "--no-trunc", "--filter", "label=org.open-go-panel.managed-runtime=php74")
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range strings.Fields(ids) {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if err := repairLegacyMySQLSocket(ctx, logger, id); err != nil {
			failures = append(failures, fmt.Errorf("container %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func repairLegacyMySQLSocket(ctx context.Context, logger *slog.Logger, id string) error {
	c, err := inspectLegacySocketContainer(ctx, id)
	if err != nil {
		return err
	}
	if !c.eligible() {
		return nil
	}
	host, err := os.Stat(legacyMySQLSocket)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if host.Mode()&os.ModeSocket == 0 {
		return nil
	}
	same, err := sameLegacySocket(host, c.socketPath())
	if err != nil || same {
		return err
	}
	// Do not restart while MySQL is down or its socket is not accepting
	// connections. Only probe when a stale mount has been detected.
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "unix", legacyMySQLSocket)
	if err != nil {
		return nil
	}
	_ = conn.Close()
	// Recheck ownership and running state just before restarting.
	current, err := inspectLegacySocketContainer(ctx, id)
	if err != nil {
		return err
	}
	if !current.eligible() || current.ID != c.ID || current.State.Pid != c.State.Pid {
		return nil
	}
	latest, err := os.Stat(legacyMySQLSocket)
	if err != nil {
		return err
	}
	if !os.SameFile(host, latest) {
		return nil // MySQL restarted again; retry on the next pass.
	}
	same, err = sameLegacySocket(latest, current.socketPath())
	if err != nil || same {
		return err
	}
	if _, err := dockerOutput(ctx, "restart", current.ID); err != nil {
		return err
	}
	current, err = inspectLegacySocketContainer(ctx, id)
	if err != nil {
		return err
	}
	if !current.eligible() {
		return errors.New("PHP container not running after socket repair")
	}
	latest, err = os.Stat(legacyMySQLSocket)
	if err != nil {
		return err
	}
	same, err = sameLegacySocket(latest, current.socketPath())
	if err != nil {
		return err
	}
	if !same {
		return errors.New("MySQL socket still stale after PHP container restart")
	}
	logger.Info("PHP 7.4 MySQL socket restored", "container", current.Name)
	return nil
}
