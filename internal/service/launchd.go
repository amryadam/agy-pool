// Package service manages the macOS launchd LaunchAgent and fail-open agy wrapper shim.
//
//     agy (wrapper in ~/.local/share/agy-pool/bin/agy)
//       -> unset AICODE_ENDPOINT_URL (keeps /voice live gRPC on TLS)
//       -> curl --max-time 0.2 http://<admin>/healthz
//            |-- 200 OK -> export CLOUD_CODE_URL
//            +-- error  -> unset CLOUD_CODE_URL (fail-open direct)
//       -> exec real agy "$@"
package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/amryadam/agy-pool/internal/store"
)

// LaunchAgentLabel is the launchd job label for the agy-pool background daemon.
const LaunchAgentLabel = "com.agypool.daemon"

// RenderPlist renders a macOS launchd LaunchAgent plist running binaryPath serve
// with RunAtLoad and KeepAlive enabled and logs directed into logDir.
func RenderPlist(binaryPath, logDir string) string {
	stdoutLog := filepath.Join(logDir, "agy-pool.stdout.log")
	stderrLog := filepath.Join(logDir, "agy-pool.stderr.log")

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	b.WriteString("\t<key>Label</key>\n")
	b.WriteString("\t<string>" + xmlEscape(LaunchAgentLabel) + "</string>\n")
	b.WriteString("\t<key>ProgramArguments</key>\n")
	b.WriteString("\t<array>\n")
	b.WriteString("\t\t<string>" + xmlEscape(binaryPath) + "</string>\n")
	b.WriteString("\t\t<string>serve</string>\n")
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n")
	b.WriteString("\t<true/>\n")
	b.WriteString("\t<key>KeepAlive</key>\n")
	b.WriteString("\t<true/>\n")
	b.WriteString("\t<key>StandardOutPath</key>\n")
	b.WriteString("\t<string>" + xmlEscape(stdoutLog) + "</string>\n")
	b.WriteString("\t<key>StandardErrorPath</key>\n")
	b.WriteString("\t<string>" + xmlEscape(stderrLog) + "</string>\n")
	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return b.String()
}

// RenderWrapper renders a POSIX sh fail-open wrapper script that routes agy
// Cloud Code traffic through agy-pool when the admin health check succeeds
// within 200ms and falls back directly to Google otherwise. It always unsets
// AICODE_ENDPOINT_URL so agy's mandatory-TLS gRPC features (such as /voice live)
// connect directly to aicode.googleapis.com:443.
func RenderWrapper(realAgyPath, adminAddr, cloudCodeAddr string) string {
	realAgyPath = strings.TrimSpace(realAgyPath)
	if realAgyPath == "" {
		realAgyPath = "$HOME/.local/bin/agy"
	} else if strings.HasPrefix(realAgyPath, "~/") {
		realAgyPath = "$HOME/" + strings.TrimPrefix(realAgyPath, "~/")
	}

	adminURL := ensureHTTPURL(adminAddr, store.DefaultAdminListen)
	cloudURL := ensureHTTPURL(cloudCodeAddr, store.DefaultCloudCodeListen)

	return fmt.Sprintf(`#!/bin/sh
# Fail-open wrapper: route Cloud Code through agy-pool when healthy, otherwise direct to Google.
# Leave AICODE_ENDPOINT_URL unset so agy's mandatory-TLS gRPC streams (/voice live) hit Google directly.
unset AICODE_ENDPOINT_URL
if curl -sf --max-time 0.2 "%s/healthz" >/dev/null 2>&1; then
  export CLOUD_CODE_URL="%s"
else
  unset CLOUD_CODE_URL
fi
exec "${AGY_POOL_REAL_AGY:-%s}" "$@"
`, adminURL, cloudURL, realAgyPath)
}

// Install writes the launchd plist and executable fail-open wrapper under homeDir,
// then loads the LaunchAgent via launchctl bootstrap.
//
// Guarantees: wrapper is written with mode 0755; existing LaunchAgent registrations
// are booted out before bootstrapping the updated plist.
func Install(binaryPath, homeDir string, runLaunchctl func(args ...string) error) (plistPath, wrapperPath string, err error) {
	if strings.TrimSpace(binaryPath) == "" {
		return "", "", errors.New("service: binaryPath must not be empty")
	}
	if strings.TrimSpace(homeDir) == "" {
		return "", "", errors.New("service: homeDir must not be empty")
	}
	if runLaunchctl == nil {
		runLaunchctl = defaultRunLaunchctl
	}

	// 1. Resolve target paths and create required directories.
	plistDir := filepath.Join(homeDir, "Library", "LaunchAgents")
	plistPath = filepath.Join(plistDir, LaunchAgentLabel+".plist")
	logDir := filepath.Join(homeDir, "Library", "Logs", "agy-pool")
	wrapperDir := filepath.Join(homeDir, ".local", "share", "agy-pool", "bin")
	wrapperPath = filepath.Join(wrapperDir, "agy")
	realAgyPath := filepath.Join(homeDir, ".local", "bin", "agy")

	for _, dir := range []string{plistDir, logDir, wrapperDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", "", fmt.Errorf("service: create dir %q: %w", dir, err)
		}
	}

	// 2. Write LaunchAgent plist and executable fail-open wrapper.
	plistContent := RenderPlist(binaryPath, logDir)
	if err := os.WriteFile(plistPath, []byte(plistContent), 0o644); err != nil {
		return "", "", fmt.Errorf("service: write plist %q: %w", plistPath, err)
	}

	wrapperContent := RenderWrapper(
		realAgyPath,
		store.DefaultAdminListen,
		store.DefaultCloudCodeListen,
	)
	if err := os.WriteFile(wrapperPath, []byte(wrapperContent), 0o755); err != nil {
		return "", "", fmt.Errorf("service: write wrapper %q: %w", wrapperPath, err)
	}
	if err := os.Chmod(wrapperPath, 0o755); err != nil {
		return "", "", fmt.Errorf("service: chmod wrapper %q: %w", wrapperPath, err)
	}

	// 3. Reload LaunchAgent via bootout (best-effort) followed by bootstrap.
	domain := guiDomain()
	_ = runLaunchctl("bootout", domain, plistPath)
	if err := runLaunchctl("bootstrap", domain, plistPath); err != nil {
		return "", "", fmt.Errorf("service: launchctl bootstrap: %w", err)
	}

	return plistPath, wrapperPath, nil
}

// Uninstall boots out the LaunchAgent and removes the plist and wrapper files under homeDir.
func Uninstall(homeDir string, runLaunchctl func(args ...string) error) error {
	if strings.TrimSpace(homeDir) == "" {
		return errors.New("service: homeDir must not be empty")
	}
	if runLaunchctl == nil {
		runLaunchctl = defaultRunLaunchctl
	}

	plistPath := filepath.Join(homeDir, "Library", "LaunchAgents", LaunchAgentLabel+".plist")
	wrapperPath := filepath.Join(homeDir, ".local", "share", "agy-pool", "bin", "agy")

	_ = runLaunchctl("bootout", guiDomain(), plistPath)

	for _, path := range []string{plistPath, wrapperPath} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("service: remove %q: %w", path, err)
		}
	}
	return nil
}

// Restart restarts the loaded LaunchAgent via launchctl kickstart -k.
func Restart(runLaunchctl func(args ...string) error) error {
	if runLaunchctl == nil {
		runLaunchctl = defaultRunLaunchctl
	}
	target := fmt.Sprintf("%s/%s", guiDomain(), LaunchAgentLabel)
	if err := runLaunchctl("kickstart", "-k", target); err != nil {
		return fmt.Errorf("service: launchctl kickstart: %w", err)
	}
	return nil
}

func guiDomain() string {
	return fmt.Sprintf("gui/%d", os.Getuid())
}

func defaultRunLaunchctl(args ...string) error {
	cmd := exec.Command("launchctl", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func ensureHTTPURL(addr, fallback string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = fallback
	}
	addr = strings.TrimRight(addr, "/")
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}
	return "http://" + addr
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}
