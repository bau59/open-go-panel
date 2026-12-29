package phpfpm

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyMySQLSocketIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mysql.sock")
	other := filepath.Join(dir, "other.sock")
	a, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := net.Listen("unix", other)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	host, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{path, true},
		{other, false},
		{filepath.Join(dir, "missing.sock"), false},
	} {
		got, err := sameLegacySocket(host, tc.path)
		if err != nil || got != tc.want {
			t.Errorf("sameLegacySocket(%s) = %v, %v; want %v", tc.path, got, err, tc.want)
		}
	}
}

func TestLegacyMySQLSocketEligibility(t *testing.T) {
	var c legacySocketContainer
	c.ID = "container-id"
	c.Name = "/ogp-php74-2"
	c.Config.Labels = map[string]string{
		"org.open-go-panel.managed-runtime": "php74",
		"org.open-go-panel.php-app-id": "2",
	}
	c.State.Running = true
	c.State.Pid = 123
	c.Mounts = append(c.Mounts, struct {
		Type string
		Source string
		Destination string
	}{Type: "bind", Source: "/run/mysqld", Destination: "/run/mysqld"})
	if !c.eligible() {
		t.Fatal("expected managed running PHP container")
	}
	c.State.Running = false
	if c.eligible() {
		t.Fatal("stopped container must not be restarted")
	}
	c.State.Running = true
	c.State.Paused = true
	if c.eligible() {
		t.Fatal("paused container must not be restarted")
	}
	c.State.Paused = false
	c.Name = "/unmanaged"
	if c.eligible() {
		t.Fatal("unmanaged container must not be restarted")
	}
	c.Name = "/ogp-php74-2"
	c.Mounts = nil
	if c.eligible() {
		t.Fatal("container without MySQL bind mount must not be restarted")
	}
}
