package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	coreCompatKVKey = "core_compat_warning"
	coreCompatPoll  = 1 * time.Minute
	coreCompatCLI   = 5 * time.Second
)

// CoreCompatRule defines the minimum compatible Sequentia Core version and
// upgrade guidance for a single canonical network ("testnet", "mainnet",
// "regtest"). Future consensus upgrades add or update the entry for their
// network instead of applying a universal version cutoff.
type CoreCompatRule struct {
	Network    string `json:"network"`
	MinVersion string `json:"min_version"`
	UpgradeURL string `json:"upgrade_url"`
	Guidance   string `json:"guidance"`
}

// DefaultCoreCompatRules holds the built-in per-network compatibility rules.
// Testnet 25.3.2 is the first configured network rule, not a global cutoff.
var DefaultCoreCompatRules = map[string]CoreCompatRule{
	"testnet": {
		Network:    "testnet",
		MinVersion: "25.3.2",
		UpgradeURL: "https://sequentiatestnet.com/download/core/",
		Guidance:   "Upgrade Sequentia Core on testnet to 25.3.2 or newer to stay compatible with network rules.",
	},
}

// CoreNodeProbe is the running version and network read directly from a
// trusted Sequentia Core RPC source (getblockchaininfo + getnetworkinfo).
type CoreNodeProbe struct {
	Network    string
	Version    int
	Subversion string
}

// CoreCompatWarning is a confirmed incompatibility for the connected node.
// Once confirmed, it persists across disconnects and unreachable checks until
// a fresh probe confirms a compatible version on the same network.
type CoreCompatWarning struct {
	Network        string `json:"network"`
	RunningVersion string `json:"running_version"`
	MinVersion     string `json:"min_version"`
	UpgradeURL     string `json:"upgrade_url"`
	Guidance       string `json:"guidance"`
	CheckedAt      int64  `json:"checked_at"`
}

type coreSemver struct {
	Major int
	Minor int
	Patch int
}

func (v coreSemver) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

func (v coreSemver) lessThan(other coreSemver) bool {
	if v.Major != other.Major {
		return v.Major < other.Major
	}
	if v.Minor != other.Minor {
		return v.Minor < other.Minor
	}
	return v.Patch < other.Patch
}

var (
	semverExactRe = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)$`)
	subverVerRe   = regexp.MustCompile(`^/[^/:]+:([0-9]+)\.([0-9]+)\.([0-9]+)(?:\.[0-9]+)?(?:\([^/]*\))?/$`)
)

func parseSemver(s string) (coreSemver, bool) {
	m := semverExactRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return coreSemver{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return coreSemver{}, false
	}
	return coreSemver{Major: maj, Minor: min, Patch: pat}, true
}

// parseCoreVersion decodes Sequentia Core's integer CLIENT_VERSION
// (10000*MAJOR + 100*MINOR + PATCH, e.g. 250302 -> 25.3.2), falling back to a
// strict BIP14 subversion string only when the integer field is absent (0).
func parseCoreVersion(versionInt int, subversion string) (coreSemver, bool) {
	if versionInt < 0 {
		return coreSemver{}, false
	}
	if versionInt > 0 {
		v := versionInt
		if v >= 10_000_000 {
			return coreSemver{Major: v / 1_000_000, Minor: (v / 10_000) % 100, Patch: (v / 100) % 100}, true
		}
		return coreSemver{Major: v / 10_000, Minor: (v / 100) % 100, Patch: v % 100}, true
	}
	m := subverVerRe.FindStringSubmatch(strings.TrimSpace(subversion))
	if m == nil {
		return coreSemver{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return coreSemver{}, false
	}
	return coreSemver{Major: maj, Minor: min, Patch: pat}, true
}

// normalizeCoreNetwork maps Sequentia Core / sequentia-connect chain names to
// canonical network keys used by CoreCompatRule.
func normalizeCoreNetwork(chain string) string {
	switch strings.ToLower(strings.TrimSpace(chain)) {
	case "test", "testnet", "sequentia-testnet", "sequentiatestnet":
		return "testnet"
	case "main", "mainnet", "sequentia", "sequentia-mainnet":
		return "mainnet"
	case "regtest", "elementsregtest", "sequentia-regtest":
		return "regtest"
	default:
		return strings.ToLower(strings.TrimSpace(chain))
	}
}

func isValidCoreNetwork(net string) bool {
	switch normalizeCoreNetwork(net) {
	case "testnet", "mainnet", "regtest":
		return true
	default:
		return false
	}
}

func isSafeUpgradeURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http"
}

func cloneCoreCompatRules(src map[string]CoreCompatRule) map[string]CoreCompatRule {
	out := make(map[string]CoreCompatRule, len(src))
	for k, r := range src {
		net := normalizeCoreNetwork(r.Network)
		if net == "" {
			net = normalizeCoreNetwork(k)
		}
		if net == "" {
			continue
		}
		r.Network = net
		out[net] = r
	}
	return out
}

// parseCoreCompatRulesJSON parses EMISSIO_CORE_COMPAT_RULES (either a JSON
// array of CoreCompatRule or a map keyed by network name), merging onto a copy
// of DefaultCoreCompatRules.
func parseCoreCompatRulesJSON(raw string) (map[string]CoreCompatRule, error) {
	rules := cloneCoreCompatRules(DefaultCoreCompatRules)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return rules, nil
	}
	if raw == "null" {
		return nil, fmt.Errorf("core compat rules must be a JSON object or array, not null")
	}
	mergeRule := func(seen map[string]bool, keyNet string, r CoreCompatRule) error {
		innerNet := normalizeCoreNetwork(r.Network)
		if keyNet != "" && innerNet != "" && keyNet != innerNet {
			return fmt.Errorf("core compat rule key %q disagrees with network %q", keyNet, r.Network)
		}
		net := innerNet
		if net == "" {
			net = keyNet
		}
		if !isValidCoreNetwork(net) {
			return fmt.Errorf("core compat rule has unsupported network %q", net)
		}
		if seen[net] {
			return fmt.Errorf("duplicate core compat rule for network %q", net)
		}
		seen[net] = true
		if _, ok := parseSemver(r.MinVersion); !ok {
			return fmt.Errorf("core compat rule %q has invalid min_version %q", net, r.MinVersion)
		}
		if !isSafeUpgradeURL(r.UpgradeURL) {
			return fmt.Errorf("core compat rule %q has invalid upgrade_url %q", net, r.UpgradeURL)
		}
		if base, ok := rules[net]; ok {
			if strings.TrimSpace(r.UpgradeURL) == "" {
				r.UpgradeURL = base.UpgradeURL
			}
			if strings.TrimSpace(r.Guidance) == "" {
				if r.MinVersion == base.MinVersion {
					r.Guidance = base.Guidance
				} else {
					r.Guidance = fmt.Sprintf("Upgrade Sequentia Core on %s to %s or newer to stay compatible with network rules.", net, r.MinVersion)
				}
			}
		} else if strings.TrimSpace(r.Guidance) == "" {
			r.Guidance = fmt.Sprintf("Upgrade Sequentia Core on %s to %s or newer to stay compatible with network rules.", net, r.MinVersion)
		}
		r.Network = net
		rules[net] = r
		return nil
	}

	seen := map[string]bool{}
	if strings.HasPrefix(raw, "[") {
		var list []CoreCompatRule
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil, err
		}
		for _, r := range list {
			if err := mergeRule(seen, "", r); err != nil {
				return nil, err
			}
		}
		return rules, nil
	}
	var byNet map[string]CoreCompatRule
	if err := json.Unmarshal([]byte(raw), &byNet); err != nil {
		return nil, err
	}
	for k, r := range byNet {
		if err := mergeRule(seen, normalizeCoreNetwork(k), r); err != nil {
			return nil, err
		}
	}
	return rules, nil
}

// evaluateCoreCompat applies the compatibility state machine:
//   - Unreachable/missing probe (`probe == nil`): preserve `prev` (never clear on
//     disconnect, never show without confirmed incompatibility).
//   - Wrong network (`expectedNetwork != ""` and `actual != expected`): preserve
//     `prev` (do not apply one network's rule to another, and do not clear a
//     confirmed warning using a different network's node).
//   - Missing rule for `actual`: preserve `prev` (absence of a rule does not
//     confirm compatibility and never acts as a universal cutoff when `prev` is nil).
//   - Matching network with rule and valid running version:
//   - running < min_version  -> confirmed warning
//   - running >= min_version -> cleared (`nil`)
func evaluateCoreCompat(expectedNetwork string, rules map[string]CoreCompatRule, prev *CoreCompatWarning, probe *CoreNodeProbe, checkedAt int64) *CoreCompatWarning {
	if probe == nil {
		return prev
	}
	actual := normalizeCoreNetwork(probe.Network)
	if actual == "" {
		return prev
	}
	expected := normalizeCoreNetwork(expectedNetwork)
	if expected != "" && actual != expected {
		return prev
	}
	rule, hasRule := rules[actual]
	if !hasRule {
		return prev
	}
	running, ok := parseCoreVersion(probe.Version, probe.Subversion)
	minVer, minOk := parseSemver(rule.MinVersion)
	if !ok || !minOk {
		return prev
	}
	if running.lessThan(minVer) {
		return &CoreCompatWarning{
			Network:        actual,
			RunningVersion: running.String(),
			MinVersion:     minVer.String(),
			UpgradeURL:     rule.UpgradeURL,
			Guidance:       rule.Guidance,
			CheckedAt:      checkedAt,
		}
	}
	if prev == nil || normalizeCoreNetwork(prev.Network) == actual {
		return nil
	}
	return prev
}

func (a *App) expectedCoreNetwork() string {
	if a.cfg.Network != "" {
		return normalizeCoreNetwork(a.cfg.Network)
	}
	return "testnet"
}

func (a *App) coreCompatRules() map[string]CoreCompatRule {
	if len(a.cfg.CoreCompatRules) > 0 {
		return cloneCoreCompatRules(a.cfg.CoreCompatRules)
	}
	return cloneCoreCompatRules(DefaultCoreCompatRules)
}

func (a *App) loadCoreCompatWarning() {
	if a.db == nil || a.cfg.NodeCLI == "" || a.cfg.NodeDatadir == "" {
		return
	}
	var raw string
	err := a.db.QueryRow("SELECT value FROM kv WHERE key = ?", coreCompatKVKey).Scan(&raw)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("core compat: load warning: %v", err)
		}
		return
	}
	if strings.TrimSpace(raw) == "" {
		return
	}
	var w CoreCompatWarning
	if err := json.Unmarshal([]byte(raw), &w); err != nil || w.Network == "" || w.RunningVersion == "" || w.MinVersion == "" {
		return
	}
	w.Network = normalizeCoreNetwork(w.Network)
	if exp := a.expectedCoreNetwork(); exp != "" && w.Network != exp {
		return
	}
	a.compatMu.Lock()
	a.coreWarning = &w
	a.compatMu.Unlock()
}

func (a *App) persistCoreCompatWarning(w *CoreCompatWarning) error {
	if a.db == nil {
		return nil
	}
	if w == nil {
		_, err := a.db.Exec("DELETE FROM kv WHERE key = ?", coreCompatKVKey)
		return err
	}
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	_, err = a.db.Exec("INSERT INTO kv (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", coreCompatKVKey, string(b))
	return err
}

func (a *App) currentCoreWarning() *CoreCompatWarning {
	a.compatMu.RLock()
	defer a.compatMu.RUnlock()
	if a.coreWarning == nil {
		return nil
	}
	cp := *a.coreWarning
	return &cp
}

func (a *App) probeConnectedCoreNode() (*CoreNodeProbe, error) {
	if a.cfg.NodeCLI == "" || a.cfg.NodeDatadir == "" {
		return nil, fmt.Errorf("no node configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), coreCompatCLI)
	defer cancel()

	bcOut, err := exec.CommandContext(ctx, a.cfg.NodeCLI, "-datadir="+a.cfg.NodeDatadir, "getblockchaininfo").Output()
	if err != nil {
		return nil, fmt.Errorf("getblockchaininfo: %w", err)
	}
	var bc struct {
		Chain string `json:"chain"`
	}
	if err := json.Unmarshal(bcOut, &bc); err != nil {
		return nil, fmt.Errorf("getblockchaininfo json: %w", err)
	}

	niOut, err := exec.CommandContext(ctx, a.cfg.NodeCLI, "-datadir="+a.cfg.NodeDatadir, "getnetworkinfo").Output()
	if err != nil {
		return nil, fmt.Errorf("getnetworkinfo: %w", err)
	}
	var ni struct {
		Version    int    `json:"version"`
		Subversion string `json:"subversion"`
	}
	if err := json.Unmarshal(niOut, &ni); err != nil {
		return nil, fmt.Errorf("getnetworkinfo json: %w", err)
	}
	return &CoreNodeProbe{
		Network:    bc.Chain,
		Version:    ni.Version,
		Subversion: ni.Subversion,
	}, nil
}

// checkCoreCompat probes the connected Sequentia Core node via trusted local
// RPC and updates the persistent warning state. State transition and kv
// persistence are serialized under compatMu; failed persistence sets
// compatDirty so the next check retries.
func (a *App) checkCoreCompat() *CoreCompatWarning {
	probe, err := a.probeConnectedCoreNode()
	if err != nil {
		probe = nil
	}
	rules := a.coreCompatRules()
	expected := a.expectedCoreNetwork()
	if probe != nil {
		actual := normalizeCoreNetwork(probe.Network)
		if actual != "" && expected != "" && actual != expected {
			log.Printf("core compat: connected node reports network %q (expected %q); preserving prior state", actual, expected)
		}
	}

	a.compatMu.Lock()
	defer a.compatMu.Unlock()

	next := evaluateCoreCompat(expected, rules, a.coreWarning, probe, now())
	changed := (a.coreWarning == nil) != (next == nil)
	if !changed && a.coreWarning != nil && next != nil {
		changed = a.coreWarning.Network != next.Network ||
			a.coreWarning.RunningVersion != next.RunningVersion ||
			a.coreWarning.MinVersion != next.MinVersion ||
			a.coreWarning.UpgradeURL != next.UpgradeURL ||
			a.coreWarning.Guidance != next.Guidance
	}
	a.coreWarning = next
	if changed || a.compatDirty {
		if err := a.persistCoreCompatWarning(next); err != nil {
			a.compatDirty = true
			log.Printf("core compat: persist warning: %v", err)
		} else {
			a.compatDirty = false
		}
	}
	if a.coreWarning == nil {
		return nil
	}
	cp := *a.coreWarning
	return &cp
}

func (a *App) startCoreCompatPoller() {
	if a.cfg.NodeCLI == "" || a.cfg.NodeDatadir == "" {
		return
	}
	go func() {
		a.checkCoreCompat()
		for range time.Tick(coreCompatPoll) {
			a.checkCoreCompat()
		}
	}()
}

func (a *App) hasLocalConnector() bool {
	for _, c := range a.cfg.Connectors {
		if c == "local" {
			return true
		}
	}
	return false
}

func (a *App) compatConfigJSON() string {
	payload := struct {
		ExpectedNetwork string                    `json:"expected_network"`
		Rules           map[string]CoreCompatRule `json:"rules"`
	}{
		ExpectedNetwork: a.expectedCoreNetwork(),
		Rules:           a.coreCompatRules(),
	}
	b, err := json.Marshal(payload)
	if err != nil {
		log.Printf("compat config marshal: %v", err)
		return ""
	}
	return string(b)
}
