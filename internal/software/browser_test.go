package software

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSharedBrowserSoftware(t *testing.T) {
	if !supportedID("browser") {
		t.Fatal("browser is not supported")
	}
	if out, err := exec.Command("bash", "-n", "-c", browserInstallScript).CombinedOutput(); err != nil {
		t.Fatalf("browser installer syntax: %v: %s", err, out)
	}
	for _, required := range []string{"browsers install chrome --install-deps", "--ignore-scripts", "PUPPETEER_SKIP_DOWNLOAD", "runuser -u nobody", "await puppeteer.launch", "apparmor_parser -r"} {
		if !strings.Contains(browserInstallScript, required) {
			t.Errorf("missing installer safeguard: %s", required)
		}
	}
}

func TestDetectSharedBrowser(t *testing.T) {
	root := t.TempDir()
	current := filepath.Join(root, "current")
	pkg := filepath.Join(current, "node_modules", "puppeteer")
	if err := os.MkdirAll(pkg, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := detectSharedBrowser(context.Background(), root); err == nil {
		t.Fatal("missing install was reported as available")
	}
	for path, content := range map[string]string{
		filepath.Join(pkg, "package.json"):      `{"version":"26.0.0"}`,
		filepath.Join(current, "puppeteer.mjs"): "export { default } from 'puppeteer';",
		filepath.Join(current, "chromium"):      "#!/bin/sh\necho 'Google Chrome for Testing 157.0'\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
	got, err := detectSharedBrowser(context.Background(), root)
	if err != nil || got != "Google Chrome for Testing 157.0 · Puppeteer 26.0.0" {
		t.Fatalf("got %q, err %v", got, err)
	}
}
