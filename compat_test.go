package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeCoreNodeCLI writes a small shell script acting as `sequentia-cli` that
// serves `getblockchaininfo` and `getnetworkinfo` from a mutable state file so
// tests can transition cleanly across incompatible, upgraded, unreachable, and
// wrong-network states.
func fakeCoreNodeCLI(t *testing.T) (cliPath, datadir, statePath string) {
	t.Helper()
	dir := t.TempDir()
	datadir = filepath.Join(dir, "node")
	if err := os.MkdirAll(datadir, 0o755); err != nil {
		t.Fatal(err)
	}
	statePath = filepath.Join(dir, "state")
	cliPath = filepath.Join(dir, "sequentia-cli")
	script := fmt.Sprintf(`#!/bin/sh
set -e
STATE="%s"
if [ ! -f "$STATE" ]; then
  echo "node unreachable" >&2
  exit 1
fi
CMD=""
for arg in "$@"; do
  CMD="$arg"
done
MODE=$(sed -n '1p' "$STATE")
CHAIN=$(sed -n '2p' "$STATE")
VER=$(sed -n '3p' "$STATE")
SUBVER=$(sed -n '4p' "$STATE")
if [ "$MODE" = "down" ]; then
  echo "could not connect to server" >&2
  exit 1
fi
case "$CMD" in
  getblockchaininfo)
    printf '{"chain":"%%s"}\n' "$CHAIN"
    ;;
  getnetworkinfo)
    printf '{"version":%%s,"subversion":"%%s"}\n' "$VER" "$SUBVER"
    ;;
  *)
    echo "unexpected command: $CMD" >&2
    exit 1
    ;;
esac
`, statePath)
	if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return cliPath, datadir, statePath
}

func setFakeCoreState(t *testing.T, statePath, mode, chain string, version int, subver string) {
	t.Helper()
	body := fmt.Sprintf("%s\n%s\n%d\n%s\n", mode, chain, version, subver)
	if err := os.WriteFile(statePath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func renderHomeWithCookie(t *testing.T, app *App, cookie *http.Cookie) string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	app.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: status %d", rec.Code)
	}
	return rec.Body.String()
}

func createAdminSessionCookie(t *testing.T, app *App) *http.Cookie {
	t.Helper()
	uid, err := createUser(app.db, "admin-compat@example.com", hashPassword("strongpassword123"), "abcdef0123", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec("UPDATE users SET is_admin = 1, email_verified_at = ? WHERE id = ?", now(), uid); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := app.createSession(rec, uid); err != nil {
		t.Fatal(err)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatal("session cookie not set")
	return nil
}

func TestCoreCompatWarningLifecycle(t *testing.T) {
	cli, datadir, statePath := fakeCoreNodeCLI(t)
	dbPath := filepath.Join(t.TempDir(), "emissio.db")
	db := mustOpenDB(dbPath)
	defer db.Close()
	seedDB(db)

	cfg := Config{
		Network:       "testnet",
		PayoutNetwork: "mainnet", // PayoutNetwork must NOT override Network!
		NodeCLI:       cli,
		NodeDatadir:   datadir,
		Connectors:    []string{"webwallet", "local"},
	}
	app := NewApp(cfg, db)
	adminCookie := createAdminSessionCookie(t, app)

	// 1. Unreachable initially: no unconfirmed warning is shown.
	setFakeCoreState(t, statePath, "down", "", 0, "")
	if w := app.checkCoreCompat(); w != nil {
		t.Fatalf("unreachable initial check must not warn, got %+v", w)
	}
	if html := renderHomeWithCookie(t, app, adminCookie); strings.Contains(html, `id="server-core-compat-banner"`) {
		t.Fatalf("unreachable initial check must not render server warning banner")
	}

	// 2. Incompatible testnet Core (25.2.7 < 25.3.2): warning confirmed and rendered
	// to admins separately from the visitor's local-node banner; anonymous visitors
	// are not falsely warned about the Emissio server's own node.
	setFakeCoreState(t, statePath, "up", "test", 250207, "/Sequentia Core:25.2.7/")
	w := app.checkCoreCompat()
	if w == nil {
		t.Fatal("expected incompatibility warning for testnet 25.2.7")
	}
	if w.Network != "testnet" || w.RunningVersion != "25.2.7" || w.MinVersion != "25.3.2" {
		t.Fatalf("unexpected warning: %+v", w)
	}
	adminHTML := renderHomeWithCookie(t, app, adminCookie)
	for _, want := range []string{`id="server-core-compat-banner"`, `id="local-core-compat-banner"`, "25.2.7", "25.3.2", "https://sequentiatestnet.com/download/core/"} {
		if !strings.Contains(adminHTML, want) {
			t.Fatalf("expected %q in rendered admin HTML", want)
		}
	}
	anonHTML := renderHomeWithCookie(t, app, nil)
	if strings.Contains(anonHTML, `id="server-core-compat-banner"`) {
		t.Fatalf("server-node warning must not be shown to non-admin visitors")
	}
	if !strings.Contains(anonHTML, `id="local-core-compat-banner"`) {
		t.Fatalf("local-node banner container must still be present when local connector is enabled")
	}

	// 3. Unreachable / disconnect after confirmed incompatibility: must NOT clear.
	setFakeCoreState(t, statePath, "down", "", 0, "")
	if w := app.checkCoreCompat(); w == nil || w.RunningVersion != "25.2.7" {
		t.Fatalf("disconnect/unreachable must preserve confirmed warning, got %+v", w)
	}
	// Reloading App from SQLite while disconnected still preserves confirmed warning.
	appRestarted := NewApp(cfg, db)
	if w := appRestarted.currentCoreWarning(); w == nil || w.RunningVersion != "25.2.7" {
		t.Fatalf("confirmed warning must persist in kv across restart while disconnected, got %+v", w)
	}
	// An App started without NodeCLI/NodeDatadir must not load an un-clearable warning.
	appNoNode := NewApp(Config{Network: "testnet"}, db)
	if w := appNoNode.currentCoreWarning(); w != nil {
		t.Fatalf("app without configured node must not load orphaned warning, got %+v", w)
	}

	// 4. Wrong-network node (mainnet reporting 25.3.2) must NOT clear a confirmed testnet warning.
	setFakeCoreState(t, statePath, "up", "main", 250302, "/Sequentia Core:25.3.2/")
	if w := appRestarted.checkCoreCompat(); w == nil || w.Network != "testnet" || w.RunningVersion != "25.2.7" {
		t.Fatalf("wrong-network node must not clear confirmed testnet warning, got %+v", w)
	}

	// 5. Upgraded on testnet (fresh check confirms 25.3.2): warning clears in memory, kv, and HTML.
	setFakeCoreState(t, statePath, "up", "test", 250302, "/Sequentia Core:25.3.2/")
	if w := appRestarted.checkCoreCompat(); w != nil {
		t.Fatalf("fresh compatible testnet check must clear warning, got %+v", w)
	}
	if html := renderHomeWithCookie(t, appRestarted, adminCookie); strings.Contains(html, `id="server-core-compat-banner"`) {
		t.Fatalf("cleared warning must not render server banner")
	}
	appAfterClear := NewApp(cfg, db)
	if w := appAfterClear.currentCoreWarning(); w != nil {
		t.Fatalf("cleared warning must also be removed from kv, got %+v", w)
	}
}

func TestCoreCompatCompatibleWrongNetworkAndRulesValidation(t *testing.T) {
	cli, datadir, statePath := fakeCoreNodeCLI(t)
	db := mustOpenDB(filepath.Join(t.TempDir(), "emissio.db"))
	defer db.Close()
	seedDB(db)

	// Compatible testnet node (25.3.2 and newer): never warns.
	appTestnet := NewApp(Config{Network: "testnet", NodeCLI: cli, NodeDatadir: datadir}, db)
	setFakeCoreState(t, statePath, "up", "test", 250302, "/Sequentia Core:25.3.2/")
	if w := appTestnet.checkCoreCompat(); w != nil {
		t.Fatalf("compatible testnet 25.3.2 must not warn, got %+v", w)
	}
	setFakeCoreState(t, statePath, "up", "test", 250400, "/Sequentia Core:25.4.0/")
	if w := appTestnet.checkCoreCompat(); w != nil {
		t.Fatalf("newer testnet 25.4.0 must not warn, got %+v", w)
	}

	// Wrong-network node connected to testnet Emissio (regtest or mainnet on 25.2.7):
	// testnet 25.3.2 rule must NOT trigger.
	setFakeCoreState(t, statePath, "up", "elementsregtest", 250207, "/Sequentia Core:25.2.7/")
	if w := appTestnet.checkCoreCompat(); w != nil {
		t.Fatalf("wrong-network regtest node must not trigger testnet warning, got %+v", w)
	}
	setFakeCoreState(t, statePath, "up", "main", 250207, "/Sequentia Core:25.2.7/")
	if w := appTestnet.checkCoreCompat(); w != nil {
		t.Fatalf("wrong-network mainnet node must not trigger testnet warning, got %+v", w)
	}

	// Mainnet Emissio with DefaultCoreCompatRules (only testnet has 25.3.2 rule):
	// 25.3.2 is NOT a universal cutoff, so mainnet 25.2.7 must not warn.
	appMainnet := NewApp(Config{Network: "mainnet", NodeCLI: cli, NodeDatadir: datadir}, db)
	setFakeCoreState(t, statePath, "up", "main", 250207, "/Sequentia Core:25.2.7/")
	if w := appMainnet.checkCoreCompat(); w != nil {
		t.Fatalf("testnet 25.3.2 must not act as a universal mainnet cutoff, got %+v", w)
	}

	// Missing rule preserves prior confirmed warning (does not clear without confirmed rule).
	prevMain := &CoreCompatWarning{Network: "mainnet", RunningVersion: "25.2.7", MinVersion: "26.0.0"}
	if got := evaluateCoreCompat("mainnet", DefaultCoreCompatRules, prevMain, &CoreNodeProbe{Network: "main", Version: 260000}, 1); got == nil {
		t.Fatal("missing rule must preserve prior confirmed warning instead of clearing unconfirmed")
	}

	// Strict version parsing: negative int or malformed subversion rejected cleanly.
	if _, ok := parseCoreVersion(-1, "/Sequentia Core:25.3.2/"); ok {
		t.Fatal("negative versionInt must not fall back to subversion")
	}
	if _, ok := parseCoreVersion(0, "/Sequentia Core:25.3.2garbage"); ok {
		t.Fatal("malformed subversion without closing slash must be rejected")
	}
	if v, ok := parseCoreVersion(0, "/Sequentia Core:25.3.2(emissio-abc)/"); !ok || v.String() != "25.3.2" {
		t.Fatalf("valid BIP14 subversion must parse, got %v %v", v, ok)
	}

	// Maintainable per-network rules: adding mainnet rule preserves testnet default
	// and inheriting upgrade_url/guidance when omitted on an override.
	rules, err := parseCoreCompatRulesJSON(`[{"network":"mainnet","min_version":"26.0.0","upgrade_url":"https://sequentia.io/download/","guidance":"Upgrade mainnet node to 26.0.0."}]`)
	if err != nil {
		t.Fatalf("parseCoreCompatRulesJSON: %v", err)
	}
	if rules["testnet"].MinVersion != "25.3.2" || rules["mainnet"].MinVersion != "26.0.0" {
		t.Fatalf("unexpected merged per-network rules: %+v", rules)
	}
	overrideTestnet, err := parseCoreCompatRulesJSON(`{"testnet":{"min_version":"25.4.0"}}`)
	if err != nil {
		t.Fatalf("overrideTestnet: %v", err)
	}
	if overrideTestnet["testnet"].UpgradeURL != DefaultCoreCompatRules["testnet"].UpgradeURL {
		t.Fatalf("override omitting url should inherit built-in URL: %+v", overrideTestnet["testnet"])
	}
	if !strings.Contains(overrideTestnet["testnet"].Guidance, "25.4.0") || strings.Contains(overrideTestnet["testnet"].Guidance, "25.3.2") {
		t.Fatalf("override bumping min_version must not inherit stale 25.3.2 guidance: %+v", overrideTestnet["testnet"])
	}
	for _, bad := range []string{
		`null`,
		`{"mainnet":{"network":"testnet","min_version":"26.0.0"}}`,
		`{"test":{"min_version":"25.3.2"},"testnet":{"min_version":"25.4.0"}}`,
		`{"testnet":{"min_version":"25.3.2","upgrade_url":"javascript:alert(1)"}}`,
		`{"unknown":{"min_version":"1.0.0"}}`,
	} {
		if _, err := parseCoreCompatRulesJSON(bad); err == nil {
			t.Fatalf("expected parseCoreCompatRulesJSON to reject %s", bad)
		}
	}

	appMainnetRule := NewApp(Config{Network: "mainnet", CoreCompatRules: rules, NodeCLI: cli, NodeDatadir: datadir}, db)
	if w := appMainnetRule.checkCoreCompat(); w == nil || w.Network != "mainnet" || w.MinVersion != "26.0.0" {
		t.Fatalf("expected mainnet 26.0.0 warning, got %+v", w)
	}
	setFakeCoreState(t, statePath, "up", "main", 260000, "/Sequentia Core:26.0.0/")
	if w := appMainnetRule.checkCoreCompat(); w != nil {
		t.Fatalf("upgraded mainnet 26.0.0 must clear warning, got %+v", w)
	}
}

func TestNodeCompatJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	cmd := exec.Command(node, "--test", "tests/node-compat.test.mjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node --test tests/node-compat.test.mjs failed: %v\n%s", err, out)
	}
}
