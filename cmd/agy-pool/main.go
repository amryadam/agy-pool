// Command agy-pool runs the local account-pool reverse proxy daemon and CLI
// for managing pooled Antigravity (agy) accounts and the macOS LaunchAgent.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/amryadam/agy-pool/internal/admin"
	"github.com/amryadam/agy-pool/internal/events"
	"github.com/amryadam/agy-pool/internal/importacct"
	"github.com/amryadam/agy-pool/internal/oauth"
	"github.com/amryadam/agy-pool/internal/proxy"
	"github.com/amryadam/agy-pool/internal/quota"
	"github.com/amryadam/agy-pool/internal/router"
	"github.com/amryadam/agy-pool/internal/service"
	"github.com/amryadam/agy-pool/internal/store"
)

const (
	adminRequestTimeout     = 2 * time.Second
	shutdownTimeout         = 10 * time.Second
	backgroundQuotaInterval = 5 * time.Minute
	agyVersionTimeout       = 2 * time.Second
)

var agyVersionRe = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)\b`)

type cliDeps struct {
	stdout            io.Writer
	stderr            io.Writer
	configDir         string
	homeDir           string
	binaryPath        string
	httpClient        *http.Client
	readKeychain      importacct.KeychainReader
	runLaunchctl      func(args ...string) error
	tokenEndpoint     string
	tokenInfoEndpoint string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], defaultDeps()); err != nil {
		fmt.Fprintf(os.Stderr, "agy-pool: %v\n", err)
		os.Exit(1)
	}
}

func defaultDeps() cliDeps {
	homeDir, _ := os.UserHomeDir()
	cfgDir := os.Getenv("AGY_POOL_CONFIG_DIR")
	if cfgDir == "" && homeDir != "" {
		cfgDir = filepath.Join(homeDir, ".config", "agy-pool")
	}
	binPath, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(binPath); err == nil {
		binPath = resolved
	}
	var runLaunchctl func(args ...string) error
	if runtime.GOOS == "darwin" {
		runLaunchctl = service.DefaultRunLaunchctl
	}
	return cliDeps{
		stdout:            os.Stdout,
		stderr:            os.Stderr,
		configDir:         cfgDir,
		homeDir:           homeDir,
		binaryPath:        binPath,
		httpClient:        &http.Client{Timeout: 30 * time.Second},
		runLaunchctl:      runLaunchctl,
		tokenEndpoint:     oauth.DefaultTokenEndpoint,
		tokenInfoEndpoint: oauth.DefaultTokenInfoEndpoint,
	}
}

func run(ctx context.Context, args []string, deps cliDeps) error {
	if deps.stdout == nil {
		deps.stdout = io.Discard
	}
	if deps.stderr == nil {
		deps.stderr = io.Discard
	}
	if deps.httpClient == nil {
		deps.httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(deps.stdout)
		return nil
	}

	switch args[0] {
	case "serve":
		return runServe(ctx, deps)
	case "status":
		return runStatus(ctx, deps)
	case "accounts":
		return runAccounts(ctx, args[1:], deps)
	case "service":
		return runService(args[1:], deps)
	default:
		printUsage(deps.stderr)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: agy-pool <command> [args]

Commands:
  serve                                  Run CloudCode, AICode, and Admin HTTP servers
  status                                 Show daemon health, accounts, cooldowns, and active pins
  accounts capture <alias>               Capture currently signed-in agy account from Keychain
  accounts list                          List configured accounts and token expiry
  accounts order <a1> <a2> ...           Set tiebreaker account priority order (triggers reload)
  accounts enable <alias>                Enable an account for routing
  accounts disable <alias>               Disable an account from routing
  accounts remove <alias>                Remove an account and its stored tokens
  service install                        Install launchd LaunchAgent and fail-open agy wrapper
  service uninstall                      Uninstall launchd LaunchAgent and wrapper
  service restart                        Restart the launchd LaunchAgent`)
}

func runServe(ctx context.Context, deps cliDeps) error {
	// 1. Load store and construct router, token manager, quota client, proxy, and admin handler.
	st, err := store.New(deps.configDir)
	if err != nil {
		return err
	}
	cfg := st.Config()

	evLog := events.NewLog(deps.stdout, 50, nil)
	qCache := quota.NewCache()

	rt := router.New(cfg.Accounts, nil)
	rt.SetQuotaLookup(qCache.LookupGroupQuota)
	tm := oauth.NewManager(st, deps.tokenEndpoint, deps.httpClient)
	tm.SetEvents(evLog)
	qc := quota.NewClient(proxy.DefaultCloudCodeUpstream, deps.httpClient)
	qc.SetCache(qCache)
	if ua := detectAgyUserAgent(ctx, expandHome(cfg.AgyBinary, deps.homeDir)); ua != "" {
		qc.ObserveUserAgent(ua)
	}

	proxySrv, err := proxy.New(proxy.Config{
		Router: rt,
		Tokens: tm,
		Quota:  qc,
		Events: evLog,
	})
	if err != nil {
		return err
	}
	adminHandler := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Quota:  qc,
		Cache:  qCache,
		Events: evLog,
	})

	// 2. Bind all three loopback listeners before serving so /healthz reflects ready proxies.
	cloudLn, err := net.Listen("tcp", cfg.Listen.CloudCode)
	if err != nil {
		return fmt.Errorf("listen cloud_code %s: %w", cfg.Listen.CloudCode, err)
	}
	aiLn, err := net.Listen("tcp", cfg.Listen.AICode)
	if err != nil {
		_ = cloudLn.Close()
		return fmt.Errorf("listen aicode %s: %w", cfg.Listen.AICode, err)
	}
	adminLn, err := net.Listen("tcp", cfg.Listen.Admin)
	if err != nil {
		_ = cloudLn.Close()
		_ = aiLn.Close()
		return fmt.Errorf("listen admin %s: %w", cfg.Listen.Admin, err)
	}

	cloudHTTP := &http.Server{
		Handler:           proxySrv.CloudCodeHandler(),
		ReadHeaderTimeout: 30 * time.Second,
	}
	aiHTTP := &http.Server{
		Handler:           proxySrv.AICodeHandler(),
		ReadHeaderTimeout: 30 * time.Second,
	}
	adminHTTP := &http.Server{
		Handler:           adminHandler,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      20 * time.Second,
	}

	fmt.Fprintf(deps.stdout, "agy-pool listening: cloud_code=%s aicode=%s admin=%s\n",
		cloudLn.Addr(), aiLn.Addr(), adminLn.Addr())

	// 3. Serve concurrently, run background quota refresh, and wait for shutdown.
	bgCtx, cancelBg := context.WithCancel(ctx)
	defer cancelBg()
	go runBackgroundQuotaRefresh(bgCtx, rt, tm, qc, qCache, backgroundQuotaInterval)
	errCh := make(chan error, 3)
	serve := func(name string, srv *http.Server, ln net.Listener) {
		if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- fmt.Errorf("%s server: %w", name, serr)
		}
	}
	go serve("cloud_code", cloudHTTP, cloudLn)
	go serve("aicode", aiHTTP, aiLn)
	go serve("admin", adminHTTP, adminLn)

	if deps.runLaunchctl != nil {
		if err := service.SetLaunchdEnv(cloudLn.Addr().String(), deps.runLaunchctl); err != nil {
			fmt.Fprintf(deps.stderr, "warning: publish launchd env: %v\n", err)
		}
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errCh:
	}

	// 4. Clear launchd env while listeners are still bound so kickstart -k
	// serializes old unsetenv before the replacement process binds and calls setenv.
	if deps.runLaunchctl != nil {
		if err := service.UnsetLaunchdEnv(deps.runLaunchctl); err != nil {
			fmt.Fprintf(deps.stderr, "warning: clear launchd env: %v\n", err)
		}
	}

	// 5. Gracefully shut down background refresh and all three HTTP servers.
	cancelBg()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	_ = adminHTTP.Shutdown(shutdownCtx)
	_ = cloudHTTP.Shutdown(shutdownCtx)
	_ = aiHTTP.Shutdown(shutdownCtx)

	return serveErr
}

func runStatus(ctx context.Context, deps cliDeps) error {
	st, err := store.New(deps.configDir)
	if err != nil {
		return err
	}
	cfg := st.Config()

	statusResp, ok := fetchLiveStatus(ctx, cfg.Listen.Admin, deps.httpClient)
	if !ok {
		fmt.Fprintf(deps.stdout, "Daemon: stopped (offline config from %s)\n", deps.configDir)
		tw := tabwriter.NewWriter(deps.stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "PRIORITY\tALIAS\tEMAIL\tENABLED")
		for i, acct := range cfg.Accounts {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%t\n", i+1, acct.Alias, acct.Email, acct.Enabled)
		}
		return tw.Flush()
	}

	fmt.Fprintf(deps.stdout, "Daemon: running (http://%s)\n", cfg.Listen.Admin)
	if activeSummary := formatActiveSummary(statusResp.Active); activeSummary != "" {
		fmt.Fprintf(deps.stdout, "Active: %s\n", activeSummary)
	}
	fmt.Fprintf(deps.stdout, "Active pins: %d\n", statusResp.ActivePins)
	tw := tabwriter.NewWriter(deps.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PRIORITY\tACTIVE\tALIAS\tEMAIL\tPINS\tSTATUS\tCOOLDOWNS")
	for i, acct := range statusResp.Accounts {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%d\t%s\t%s\n",
			i+1,
			formatAccountActiveGroups(acct.Alias, statusResp.Active),
			acct.Alias,
			acct.Email,
			acct.Pins,
			formatAccountState(acct.AccountStatus),
			formatCooldowns(acct.Cooldowns),
		)
	}
	return tw.Flush()
}

func runAccounts(ctx context.Context, args []string, deps cliDeps) error {
	if len(args) == 0 {
		return errors.New("accounts requires a subcommand: capture, list, order, enable, disable, remove")
	}

	switch args[0] {
	case "capture":
		if len(args) != 2 {
			return errors.New("usage: agy-pool accounts capture <alias>")
		}
		return runAccountsCapture(ctx, args[1], deps)
	case "list":
		return runAccountsList(deps)
	case "order":
		if len(args) < 2 {
			return errors.New("usage: agy-pool accounts order <a1> [a2...]")
		}
		return runAccountsOrder(ctx, args[1:], deps)
	case "enable":
		if len(args) != 2 {
			return errors.New("usage: agy-pool accounts enable <alias>")
		}
		return runAccountsSetEnabled(ctx, args[1], true, deps)
	case "disable":
		if len(args) != 2 {
			return errors.New("usage: agy-pool accounts disable <alias>")
		}
		return runAccountsSetEnabled(ctx, args[1], false, deps)
	case "remove":
		if len(args) != 2 {
			return errors.New("usage: agy-pool accounts remove <alias>")
		}
		return runAccountsRemove(ctx, args[1], deps)
	default:
		return fmt.Errorf("unknown accounts subcommand %q", args[0])
	}
}

func runAccountsCapture(ctx context.Context, alias string, deps cliDeps) error {
	// 1. Capture active agy credentials from macOS Keychain.
	imported, err := importacct.CaptureCurrentAgy(alias, deps.readKeychain)
	if err != nil {
		return err
	}

	st, err := store.New(deps.configDir)
	if err != nil {
		return err
	}
	cfg := st.Config()

	// 2. Resolve OAuth client pair from agy_binary if not yet configured.
	if cfg.OAuth.ClientID == "" || cfg.OAuth.ClientSecret == "" {
		agyPath := expandHome(cfg.AgyBinary, deps.homeDir)
		pairs, err := oauth.ExtractCandidatePairs(agyPath)
		if err != nil {
			return fmt.Errorf("extract OAuth credentials from %q: %w", agyPath, err)
		}
		if len(pairs) == 0 {
			return fmt.Errorf("no OAuth client credentials found in %q", agyPath)
		}

		if imported.Token.AccessToken != "" {
			if aud, err := oauth.LookupTokenAudience(ctx, deps.tokenInfoEndpoint, imported.Token.AccessToken, deps.httpClient); err == nil && aud != "" {
				pairs = oauth.FilterPairsByClientID(pairs, aud)
			}
		}

		working, tokResp, err := oauth.ResolveWorkingPair(ctx, deps.tokenEndpoint, pairs, imported.Token.RefreshToken, deps.httpClient)
		if err != nil {
			return fmt.Errorf("resolve working OAuth client pair: %w", err)
		}
		cfg.OAuth = store.OAuthConfig{
			ClientID:     working.ClientID,
			ClientSecret: working.ClientSecret,
		}
		if tokResp.AccessToken != "" {
			imported.Token.AccessToken = tokResp.AccessToken
		}
		if tokResp.TokenType != "" {
			imported.Token.TokenType = tokResp.TokenType
		}
		if tokResp.RefreshToken != "" {
			imported.Token.RefreshToken = tokResp.RefreshToken
		}
		if tokResp.ExpiresIn > 0 {
			imported.Token.Expiry = time.Now().UTC().Add(time.Duration(tokResp.ExpiresIn) * time.Second)
		}
	}

	// 3. Upsert account in config, persist token, and notify running daemon.
	updated := false
	for i := range cfg.Accounts {
		if cfg.Accounts[i].Alias == imported.Alias {
			cfg.Accounts[i].Email = imported.Email
			cfg.Accounts[i].Enabled = true
			updated = true
			break
		}
	}
	if !updated {
		cfg.Accounts = append(cfg.Accounts, store.AccountConfig{
			Alias:   imported.Alias,
			Email:   imported.Email,
			Enabled: true,
		})
	}

	if err := st.SaveConfig(cfg); err != nil {
		return err
	}
	if err := st.SaveToken(imported.Alias, imported.Token); err != nil {
		return err
	}

	reloaded := notifyReload(ctx, cfg.Listen.Admin, deps.httpClient, deps.stderr)
	fmt.Fprintf(deps.stdout, "Captured account %q (%s)%s\n", imported.Alias, imported.Email, reloadSuffix(reloaded))
	return nil
}

func runAccountsList(deps cliDeps) error {
	st, err := store.New(deps.configDir)
	if err != nil {
		return err
	}
	cfg := st.Config()

	tw := tabwriter.NewWriter(deps.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PRIORITY\tALIAS\tEMAIL\tENABLED\tTOKEN_EXPIRY")
	for i, acct := range cfg.Accounts {
		expiry := "missing"
		if tok, ok := st.Token(acct.Alias); ok {
			if tok.Expiry.IsZero() {
				expiry = "unknown"
			} else {
				expiry = tok.Expiry.UTC().Format(time.RFC3339)
			}
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%t\t%s\n", i+1, acct.Alias, acct.Email, acct.Enabled, expiry)
	}
	return tw.Flush()
}

func runAccountsOrder(ctx context.Context, aliases []string, deps cliDeps) error {
	st, err := store.New(deps.configDir)
	if err != nil {
		return err
	}
	cfg := st.Config()

	byAlias := make(map[string]store.AccountConfig, len(cfg.Accounts))
	for _, acct := range cfg.Accounts {
		byAlias[acct.Alias] = acct
	}

	seen := make(map[string]bool, len(aliases))
	ordered := make([]store.AccountConfig, 0, len(cfg.Accounts))
	for _, alias := range aliases {
		if seen[alias] {
			return fmt.Errorf("duplicate alias %q in order list", alias)
		}
		acct, ok := byAlias[alias]
		if !ok {
			return fmt.Errorf("account %q not found", alias)
		}
		seen[alias] = true
		ordered = append(ordered, acct)
	}
	for _, acct := range cfg.Accounts {
		if !seen[acct.Alias] {
			ordered = append(ordered, acct)
		}
	}

	cfg.Accounts = ordered
	if err := st.SaveConfig(cfg); err != nil {
		return err
	}

	reloaded := notifyReload(ctx, cfg.Listen.Admin, deps.httpClient, deps.stderr)
	fmt.Fprintf(deps.stdout, "Updated account order%s\n", reloadSuffix(reloaded))
	return nil
}

func runAccountsSetEnabled(ctx context.Context, alias string, enabled bool, deps cliDeps) error {
	st, err := store.New(deps.configDir)
	if err != nil {
		return err
	}
	cfg := st.Config()

	found := false
	for i := range cfg.Accounts {
		if cfg.Accounts[i].Alias == alias {
			cfg.Accounts[i].Enabled = enabled
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("account %q not found", alias)
	}

	if err := st.SaveConfig(cfg); err != nil {
		return err
	}

	reloaded := notifyReload(ctx, cfg.Listen.Admin, deps.httpClient, deps.stderr)
	verb := "Disabled"
	if enabled {
		verb = "Enabled"
	}
	fmt.Fprintf(deps.stdout, "%s account %q%s\n", verb, alias, reloadSuffix(reloaded))
	return nil
}

func runAccountsRemove(ctx context.Context, alias string, deps cliDeps) error {
	st, err := store.New(deps.configDir)
	if err != nil {
		return err
	}
	cfg := st.Config()

	found := false
	for _, acct := range cfg.Accounts {
		if acct.Alias == alias {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("account %q not found", alias)
	}

	if err := st.DeleteAccount(alias); err != nil {
		return err
	}

	reloaded := notifyReload(ctx, cfg.Listen.Admin, deps.httpClient, deps.stderr)
	fmt.Fprintf(deps.stdout, "Removed account %q%s\n", alias, reloadSuffix(reloaded))
	return nil
}

func runService(args []string, deps cliDeps) error {
	if len(args) == 0 {
		return errors.New("service requires a subcommand: install, uninstall, restart")
	}

	switch args[0] {
	case "install":
		plistPath, wrapperPath, err := service.Install(deps.binaryPath, deps.homeDir, deps.runLaunchctl)
		if err != nil {
			return err
		}
		fmt.Fprintf(deps.stdout, "Installed LaunchAgent: %s\n", plistPath)
		fmt.Fprintf(deps.stdout, "Installed wrapper:     %s\n", wrapperPath)
		fmt.Fprintf(deps.stdout, "Installed env hook:    %s\n", service.EnvHookPath(deps.homeDir))
		fmt.Fprintln(deps.stdout, "\nAdd the wrapper directory and fail-open env hook to your shell profile (~/.zprofile):")
		fmt.Fprintln(deps.stdout, `  export PATH="$HOME/.local/share/agy-pool/bin:$HOME/.local/bin:$PATH"`)
		fmt.Fprintln(deps.stdout, `  [ -r "$HOME/.local/share/agy-pool/env.sh" ] && . "$HOME/.local/share/agy-pool/env.sh"`)
		return nil
	case "uninstall":
		if err := service.Uninstall(deps.homeDir, deps.runLaunchctl); err != nil {
			return err
		}
		fmt.Fprintln(deps.stdout, "Uninstalled agy-pool LaunchAgent and wrapper")
		return nil
	case "restart":
		if err := service.Restart(deps.runLaunchctl); err != nil {
			return err
		}
		fmt.Fprintln(deps.stdout, "Restarted agy-pool LaunchAgent")
		return nil
	default:
		return fmt.Errorf("unknown service subcommand %q", args[0])
	}
}

func fetchLiveStatus(ctx context.Context, adminAddr string, client *http.Client) (admin.StatusResponse, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, adminRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+adminAddr+"/status", nil)
	if err != nil {
		return admin.StatusResponse{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return admin.StatusResponse{}, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return admin.StatusResponse{}, false
	}
	var status admin.StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return admin.StatusResponse{}, false
	}
	return status, true
}

func notifyReload(ctx context.Context, adminAddr string, client *http.Client, stderr io.Writer) bool {
	if adminAddr == "" {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, adminRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://"+adminAddr+"/reload", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(stderr, "warning: daemon reload returned HTTP %d\n", resp.StatusCode)
		return false
	}
	return true
}

func reloadSuffix(reloaded bool) string {
	if reloaded {
		return " (daemon reloaded)"
	}
	return ""
}

func formatActiveSummary(active map[router.ModelGroup]string) string {
	if len(active) == 0 {
		return ""
	}
	gemini := active[router.GroupGemini]
	thirdParty := active[router.Group3P]
	switch {
	case gemini != "" && gemini == thirdParty:
		return fmt.Sprintf("%s (gemini, 3p)", gemini)
	case gemini != "" && thirdParty != "":
		return fmt.Sprintf("gemini=%s, 3p=%s", gemini, thirdParty)
	case gemini != "":
		return fmt.Sprintf("gemini=%s", gemini)
	case thirdParty != "":
		return fmt.Sprintf("3p=%s", thirdParty)
	default:
		return ""
	}
}

func formatAccountActiveGroups(alias string, active map[router.ModelGroup]string) string {
	var groups []string
	if active[router.GroupGemini] == alias {
		groups = append(groups, string(router.GroupGemini))
	}
	if active[router.Group3P] == alias {
		groups = append(groups, string(router.Group3P))
	}
	if len(groups) == 0 {
		return "-"
	}
	return strings.Join(groups, ",")
}

func formatAccountState(acct router.AccountStatus) string {
	switch {
	case !acct.Enabled:
		return "disabled"
	case acct.Suspended:
		return "suspended"
	case acct.AuthError:
		return "auth_error"
	case len(acct.Cooldowns) > 0:
		return "cooldown"
	default:
		return "ready"
	}
}

func formatCooldowns(cooldowns map[router.ModelGroup]time.Time) string {
	if len(cooldowns) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(cooldowns))
	for k := range cooldowns {
		keys = append(keys, string(k))
	}
	slices.Sort(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		ts := cooldowns[router.ModelGroup(k)].UTC().Format(time.RFC3339)
		parts = append(parts, fmt.Sprintf("%s=%s", k, ts))
	}
	return strings.Join(parts, ",")
}

func expandHome(path, homeDir string) string {
	if strings.HasPrefix(path, "~/") && homeDir != "" {
		return filepath.Join(homeDir, strings.TrimPrefix(path, "~/"))
	}
	return path
}

// parseAgyVersion extracts a semantic version string from agy --version output.
//
// Examples: "agy version 1.2.3" -> "1.2.3", "v0.4.12-beta.1" -> "0.4.12-beta.1".
func parseAgyVersion(output string) (string, bool) {
	m := agyVersionRe.FindStringSubmatch(output)
	if len(m) < 2 {
		return "", false
	}
	return m[1], true
}

func detectAgyUserAgent(ctx context.Context, agyBinary string) string {
	agyBinary = strings.TrimSpace(agyBinary)
	if agyBinary == "" {
		return ""
	}
	vctx, cancel := context.WithTimeout(ctx, agyVersionTimeout)
	defer cancel()
	out, err := exec.CommandContext(vctx, agyBinary, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	ver, ok := parseAgyVersion(string(out))
	if !ok {
		return ""
	}
	return fmt.Sprintf("antigravity/cli/%s (%s; %s; auth_method=consumer)", ver, runtime.GOOS, runtime.GOARCH)
}

func runBackgroundQuotaRefresh(
	ctx context.Context,
	rt *router.Router,
	tm *oauth.TokenManager,
	qc *quota.Client,
	cache *quota.Cache,
	interval time.Duration,
) {
	refreshOnce := func() {
		accounts, _ := rt.Snapshot()
		var eligible []string
		for _, acct := range accounts {
			if !acct.Enabled || acct.Suspended || acct.AuthError {
				continue
			}
			if tm.HasAuthError(acct.Alias) {
				continue
			}
			eligible = append(eligible, acct.Alias)
		}
		if len(eligible) == 0 {
			return
		}

		var wg sync.WaitGroup
		for _, alias := range eligible {
			wg.Add(1)
			go func(a string) {
				defer wg.Done()
				tok, err := tm.AccessToken(ctx, a)
				if err != nil {
					return
				}
				_, _ = qc.FetchSummary(ctx, a, tok, "")
			}(alias)
		}
		wg.Wait()
		if ctx.Err() == nil {
			cache.MarkRefreshed(time.Now())
		}
	}

	refreshOnce()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refreshOnce()
		}
	}
}
