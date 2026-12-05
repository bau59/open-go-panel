package software

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed browser-install.sh
var browserInstallScript string

const browserRoot = "/opt/open-go-panel/browser"

func browserStatus(ctx context.Context) Item {
	item := Item{
		ID: "browser", Name: "Chromium + Puppeteer",
		Description: "One shared Chrome for Testing browser (Chromium engine) and its matching Puppeteer Node.js package.",
		Detail:      "/opt/open-go-panel/browser/current · chromium and puppeteer commands for all Linux users. Requires Node.js 24 LTS. No separate headless-shell download.",
	}
	version, err := detectSharedBrowser(ctx, browserRoot)
	if err == nil {
		item.Installed = true
		item.Version = version
	} else {
		item.Version = "not installed or incomplete"
	}
	return item
}

func detectSharedBrowser(ctx context.Context, root string) (string, error) {
	current := filepath.Join(root, "current")
	data, err := os.ReadFile(filepath.Join(current, "node_modules", "puppeteer", "package.json"))
	if err != nil {
		return "", err
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "", err
	}
	if pkg.Version == "" {
		return "", errors.New("missing Puppeteer version")
	}
	if _, err := os.Stat(filepath.Join(current, "puppeteer.mjs")); err != nil {
		return "", err
	}
	out, err := commandOutput(ctx, filepath.Join(current, "chromium"), "--version")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out) + " · Puppeteer " + pkg.Version, nil
}

func installBrowser(ctx context.Context) error {
	if _, err := exec.LookPath("node"); err != nil {
		return errors.New("install Node.js 24 LTS before Chromium + Puppeteer")
	}
	if _, err := exec.LookPath("npm"); err != nil {
		return errors.New("npm is required; install Node.js 24 LTS first")
	}
	return runShell(ctx, browserInstallScript)
}
