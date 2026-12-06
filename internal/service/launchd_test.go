package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderPlistContainsKeepAliveAndServe(t *testing.T) {
	t.Parallel()

	plist := RenderPlist("/usr/local/bin/agy-pool", "/tmp/agy & logs")

	checks := []string{
		"<string>" + LaunchAgentLabel + "</string>",
		"<string>/usr/local/bin/agy-pool</string>",
		"<string>serve</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
		"<true/>",
		"<key>StandardOutPath</key>",
		"<key>StandardErrorPath</key>",
		"/tmp/agy &amp; logs/agy-pool.stdout.log",
		"/tmp/agy &amp; logs/agy-pool.stderr.log",
	}
	for _, want := range checks {
		if !strings.Contains(plist, want) {
			t.Errorf("RenderPlist() missing %q\ngot:\n%s", want, plist)
		}
	}
}

func TestRenderWrapperFailOpenScript(t *testing.T) {
	t.Parallel()

	script := RenderWrapper(
		"/opt/agy/bin/agy",
		"127.0.0.1:8319",
		"127.0.0.1:8317",
		"127.0.0.1:8318",
	)

	checks := []string{
		"#!/bin/sh",
		`curl -sf --max-time 0.2 "http://127.0.0.1:8319/healthz"`,
		`export CLOUD_CODE_URL="http://127.0.0.1:8317"`,
		`export AICODE_ENDPOINT_URL="http://127.0.0.1:8318"`,
		"unset CLOUD_CODE_URL AICODE_ENDPOINT_URL",
		`exec "${AGY_POOL_REAL_AGY:-/opt/agy/bin/agy}" "$@"`,
	}
	for _, want := range checks {
		if !strings.Contains(script, want) {
			t.Errorf("RenderWrapper() missing %q\ngot:\n%s", want, script)
		}
	}
}

func TestInstallWritesPlistAndExecutableWrapper(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	var calls [][]string
	stubLaunchctl := func(args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		return nil
	}

	plistPath, wrapperPath, err := Install("/opt/bin/agy-pool", homeDir, stubLaunchctl)
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}

	wantPlist := filepath.Join(homeDir, "Library", "LaunchAgents", LaunchAgentLabel+".plist")
	if plistPath != wantPlist {
		t.Errorf("plistPath = %q, want %q", plistPath, wantPlist)
	}
	wantWrapper := filepath.Join(homeDir, ".local", "share", "agy-pool", "bin", "agy")
	if wrapperPath != wantWrapper {
		t.Errorf("wrapperPath = %q, want %q", wrapperPath, wantWrapper)
	}

	plistBytes, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	if !strings.Contains(string(plistBytes), "/opt/bin/agy-pool") {
		t.Errorf("plist missing binary path: %s", string(plistBytes))
	}

	wrapperInfo, err := os.Stat(wrapperPath)
	if err != nil {
		t.Fatalf("stat wrapper: %v", err)
	}
	if gotMode := wrapperInfo.Mode().Perm(); gotMode != 0o755 {
		t.Errorf("wrapper mode = %04o, want 0755", gotMode)
	}

	wrapperBytes, err := os.ReadFile(wrapperPath)
	if err != nil {
		t.Fatalf("read wrapper: %v", err)
	}
	if !strings.Contains(string(wrapperBytes), "curl -sf --max-time 0.2") {
		t.Errorf("wrapper missing health check: %s", string(wrapperBytes))
	}

	sawBootstrap := false
	for _, c := range calls {
		if len(c) >= 3 && c[0] == "bootstrap" && c[2] == plistPath {
			sawBootstrap = true
		}
	}
	if !sawBootstrap {
		t.Errorf("launchctl calls = %v, expected bootstrap with %q", calls, plistPath)
	}
}

func TestUninstallAndRestart(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	var calls [][]string
	stubLaunchctl := func(args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		return nil
	}

	plistPath, wrapperPath, err := Install("/opt/bin/agy-pool", homeDir, stubLaunchctl)
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}

	calls = nil
	if err := Restart(stubLaunchctl); err != nil {
		t.Fatalf("Restart() error = %v", err)
	}
	if len(calls) != 1 || len(calls[0]) < 3 || calls[0][0] != "kickstart" || calls[0][1] != "-k" || !strings.HasSuffix(calls[0][2], "/"+LaunchAgentLabel) {
		t.Errorf("Restart() launchctl calls = %v, want kickstart -k gui/<uid>/%s", calls, LaunchAgentLabel)
	}

	calls = nil
	if err := Uninstall(homeDir, stubLaunchctl); err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if len(calls) != 1 || len(calls[0]) < 3 || calls[0][0] != "bootout" || calls[0][2] != plistPath {
		t.Errorf("Uninstall() launchctl calls = %v, want bootout with %q", calls, plistPath)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Errorf("plist still exists after Uninstall: err=%v", err)
	}
	if _, err := os.Stat(wrapperPath); !os.IsNotExist(err) {
		t.Errorf("wrapper still exists after Uninstall: err=%v", err)
	}
}
