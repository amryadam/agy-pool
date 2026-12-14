package service

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	)

	checks := []string{
		"#!/bin/sh",
		"unset AICODE_ENDPOINT_URL",
		`curl -sf --max-time 0.2 "http://127.0.0.1:8319/healthz"`,
		`export CLOUD_CODE_URL="http://127.0.0.1:8317"`,
		"unset CLOUD_CODE_URL",
		`exec "${AGY_POOL_REAL_AGY:-/opt/agy/bin/agy}" "$@"`,
	}
	for _, want := range checks {
		if !strings.Contains(script, want) {
			t.Errorf("RenderWrapper() missing %q\ngot:\n%s", want, script)
		}
	}
	if strings.Contains(script, "export AICODE_ENDPOINT_URL") {
		t.Errorf("RenderWrapper() must not export AICODE_ENDPOINT_URL\ngot:\n%s", script)
	}
}

func TestRenderedWrapperRuntimeEnv(t *testing.T) {
	t.Parallel()

	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer healthSrv.Close()

	runWrapper := func(t *testing.T, adminAddr string) string {
		t.Helper()
		scriptPath := filepath.Join(t.TempDir(), "agy")
		script := RenderWrapper("/nonexistent/agy", adminAddr, "127.0.0.1:8317")
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write wrapper: %v", err)
		}
		cmd := exec.Command(scriptPath)
		cmd.Env = append(os.Environ(),
			"AGY_POOL_REAL_AGY=/usr/bin/env",
			"CLOUD_CODE_URL=http://stale.example",
			"AICODE_ENDPOINT_URL=http://127.0.0.1:8318",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("run wrapper: %v\noutput:\n%s", err, string(out))
		}
		return string(out)
	}

	healthyEnv := runWrapper(t, healthSrv.URL)
	if !strings.Contains(healthyEnv, "CLOUD_CODE_URL=http://127.0.0.1:8317\n") {
		t.Errorf("healthy wrapper missing CLOUD_CODE_URL\nenv:\n%s", healthyEnv)
	}
	if strings.Contains(healthyEnv, "AICODE_ENDPOINT_URL=") {
		t.Errorf("healthy wrapper leaked AICODE_ENDPOINT_URL\nenv:\n%s", healthyEnv)
	}

	healthSrv.Close()
	unhealthyEnv := runWrapper(t, healthSrv.URL)
	if strings.Contains(unhealthyEnv, "CLOUD_CODE_URL=") {
		t.Errorf("unhealthy wrapper leaked CLOUD_CODE_URL\nenv:\n%s", unhealthyEnv)
	}
	if strings.Contains(unhealthyEnv, "AICODE_ENDPOINT_URL=") {
		t.Errorf("unhealthy wrapper leaked AICODE_ENDPOINT_URL\nenv:\n%s", unhealthyEnv)
	}
}

func TestRenderEnvHookRuntimeEnv(t *testing.T) {
	t.Parallel()

	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer healthSrv.Close()

	sourceHook := func(t *testing.T, adminAddr string) string {
		t.Helper()
		hookPath := filepath.Join(t.TempDir(), "env.sh")
		hook := RenderEnvHook(adminAddr, "127.0.0.1:8317")
		if err := os.WriteFile(hookPath, []byte(hook), 0o644); err != nil {
			t.Fatalf("write env hook: %v", err)
		}
		cmd := exec.Command("/bin/sh", "-c", `. "$1" && /usr/bin/env`, "_", hookPath)
		cmd.Env = append(os.Environ(),
			"CLOUD_CODE_URL=http://stale.example",
			"AICODE_ENDPOINT_URL=http://127.0.0.1:8318",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("source env hook: %v\noutput:\n%s", err, string(out))
		}
		return string(out)
	}

	healthyEnv := sourceHook(t, healthSrv.URL)
	if !strings.Contains(healthyEnv, "CLOUD_CODE_URL=http://127.0.0.1:8317\n") {
		t.Errorf("healthy env hook missing CLOUD_CODE_URL\nenv:\n%s", healthyEnv)
	}
	if strings.Contains(healthyEnv, "AICODE_ENDPOINT_URL=") {
		t.Errorf("healthy env hook leaked AICODE_ENDPOINT_URL\nenv:\n%s", healthyEnv)
	}

	healthSrv.Close()
	unhealthyEnv := sourceHook(t, healthSrv.URL)
	if strings.Contains(unhealthyEnv, "CLOUD_CODE_URL=") {
		t.Errorf("unhealthy env hook leaked CLOUD_CODE_URL\nenv:\n%s", unhealthyEnv)
	}
	if strings.Contains(unhealthyEnv, "AICODE_ENDPOINT_URL=") {
		t.Errorf("unhealthy env hook leaked AICODE_ENDPOINT_URL\nenv:\n%s", unhealthyEnv)
	}
}

func TestSetAndUnsetLaunchdEnv(t *testing.T) {
	t.Parallel()

	var calls [][]string
	stub := func(args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		return nil
	}

	if err := SetLaunchdEnv("127.0.0.1:8317", stub); err != nil {
		t.Fatalf("SetLaunchdEnv() error = %v", err)
	}
	wantSet := [][]string{
		{"setenv", "CLOUD_CODE_URL", "http://127.0.0.1:8317"},
		{"unsetenv", "AICODE_ENDPOINT_URL"},
	}
	if len(calls) != len(wantSet) {
		t.Fatalf("SetLaunchdEnv calls = %v, want %v", calls, wantSet)
	}
	for i := range wantSet {
		if strings.Join(calls[i], " ") != strings.Join(wantSet[i], " ") {
			t.Errorf("SetLaunchdEnv call[%d] = %v, want %v", i, calls[i], wantSet[i])
		}
	}

	calls = nil
	if err := UnsetLaunchdEnv(stub); err != nil {
		t.Fatalf("UnsetLaunchdEnv() error = %v", err)
	}
	wantUnset := [][]string{
		{"unsetenv", "CLOUD_CODE_URL"},
		{"unsetenv", "AICODE_ENDPOINT_URL"},
	}
	if len(calls) != len(wantUnset) {
		t.Fatalf("UnsetLaunchdEnv calls = %v, want %v", calls, wantUnset)
	}
	for i := range wantUnset {
		if strings.Join(calls[i], " ") != strings.Join(wantUnset[i], " ") {
			t.Errorf("UnsetLaunchdEnv call[%d] = %v, want %v", i, calls[i], wantUnset[i])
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

	envHookPath := EnvHookPath(homeDir)
	envHookBytes, err := os.ReadFile(envHookPath)
	if err != nil {
		t.Fatalf("read env hook %q: %v", envHookPath, err)
	}
	if !strings.Contains(string(envHookBytes), `export CLOUD_CODE_URL="http://127.0.0.1:8317"`) {
		t.Errorf("env hook missing CLOUD_CODE_URL export:\n%s", string(envHookBytes))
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
	sawBootout := false
	sawUnsetCloud := false
	for _, c := range calls {
		if len(c) >= 3 && c[0] == "bootout" && c[2] == plistPath {
			sawBootout = true
		}
		if len(c) == 2 && c[0] == "unsetenv" && c[1] == "CLOUD_CODE_URL" {
			sawUnsetCloud = true
		}
	}
	if !sawBootout || !sawUnsetCloud {
		t.Errorf("Uninstall() launchctl calls = %v, want bootout %q and unsetenv CLOUD_CODE_URL", calls, plistPath)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Errorf("plist still exists after Uninstall: err=%v", err)
	}
	if _, err := os.Stat(wrapperPath); !os.IsNotExist(err) {
		t.Errorf("wrapper still exists after Uninstall: err=%v", err)
	}
	if _, err := os.Stat(EnvHookPath(homeDir)); !os.IsNotExist(err) {
		t.Errorf("env hook still exists after Uninstall: err=%v", err)
	}
}
