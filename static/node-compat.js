// Permanent in-app Sequentia Core compatibility check for the local connector
// (sequentia-connect on 127.0.0.1:7419). Uses only the connected node's running
// version and network from sequentia-connect's live getNetwork() RPC (which
// queries Core's getblockchaininfo + getnetworkinfo directly), never a static
// banner or user list. Confirmed incompatibilities persist in localStorage
// keyed per canonical network across disconnects and unreachable checks until a
// fresh check confirms a compatible version on the matching network.

export const STORAGE_PREFIX = 'emissio.coreCompatWarning.';
export const STORAGE_SEQ_PREFIX = 'emissio.coreCompatCheckedAt.';
export const CONNECTOR_CHOICE_KEY = 'emissio.connector';

export function storageKeyForNetwork(network) {
  return STORAGE_PREFIX + normalizeCoreNetwork(network || 'testnet');
}

function seqKeyForNetwork(network) {
  return STORAGE_SEQ_PREFIX + normalizeCoreNetwork(network || 'testnet');
}

export function normalizeCoreNetwork(chain) {
  const s = String(chain || '').trim().toLowerCase();
  if (s === 'test' || s === 'testnet' || s === 'sequentia-testnet' || s === 'sequentiatestnet') return 'testnet';
  if (s === 'main' || s === 'mainnet' || s === 'sequentia' || s === 'sequentia-mainnet') return 'mainnet';
  if (s === 'regtest' || s === 'elementsregtest' || s === 'sequentia-regtest') return 'regtest';
  return s;
}

export function parseSemver(s) {
  const m = /^(\d+)\.(\d+)\.(\d+)$/.exec(String(s || '').trim());
  if (!m) return null;
  const major = Number(m[1]);
  const minor = Number(m[2]);
  const patch = Number(m[3]);
  if (!Number.isSafeInteger(major) || !Number.isSafeInteger(minor) || !Number.isSafeInteger(patch)) return null;
  return { major, minor, patch };
}

export function parseCoreVersion(versionInt, subversion) {
  if (typeof versionInt === 'number') {
    if (!Number.isSafeInteger(versionInt) || versionInt < 0) return null;
    if (versionInt > 0) {
      if (versionInt >= 10_000_000) {
        return {
          major: Math.floor(versionInt / 1_000_000),
          minor: Math.floor(versionInt / 10_000) % 100,
          patch: Math.floor(versionInt / 100) % 100,
        };
      }
      return {
        major: Math.floor(versionInt / 10_000),
        minor: Math.floor(versionInt / 100) % 100,
        patch: versionInt % 100,
      };
    }
  } else if (versionInt != null) {
    return null;
  }
  const m = /^\/[^/:]+:(\d+)\.(\d+)\.(\d+)(?:\.\d+)?(?:\([^/]*\))?\/$/.exec(String(subversion || '').trim());
  if (!m) return null;
  const major = Number(m[1]);
  const minor = Number(m[2]);
  const patch = Number(m[3]);
  if (!Number.isSafeInteger(major) || !Number.isSafeInteger(minor) || !Number.isSafeInteger(patch)) return null;
  return { major, minor, patch };
}

export function formatSemver(v) {
  return `${v.major}.${v.minor}.${v.patch}`;
}

export function semverLessThan(a, b) {
  if (a.major !== b.major) return a.major < b.major;
  if (a.minor !== b.minor) return a.minor < b.minor;
  return a.patch < b.patch;
}

export function isSafeUpgradeURL(url) {
  try {
    const u = new URL(String(url || ''));
    return u.protocol === 'https:' || u.protocol === 'http:';
  } catch {
    return false;
  }
}

/**
 * Pure compatibility state transition returning an explicit action:
 * - { action: 'preserve', warning: prev } on unreachable/missing probe,
 *   wrong network, missing rule, or unparseable version (never writes/clears).
 * - { action: 'warn', warning } on confirmed incompatibility.
 * - { action: 'clear', warning: null } on confirmed compatibility on the matching network.
 */
export function evaluateCoreCompat({ expectedNetwork, rules, prev, probe, nowSec = Math.floor(Date.now() / 1000) }) {
  const prior = prev || null;
  if (!probe || typeof probe !== 'object') return { action: 'preserve', warning: prior };
  const actual = normalizeCoreNetwork(probe.network);
  if (!actual) return { action: 'preserve', warning: prior };
  const expected = normalizeCoreNetwork(expectedNetwork);
  if (expected && actual !== expected) return { action: 'preserve', warning: prior };

  const rule = rules && rules[actual];
  if (!rule) return { action: 'preserve', warning: prior };

  const core = probe.core && typeof probe.core === 'object' ? probe.core : probe;
  const running = parseCoreVersion(core.version, core.subversion);
  const minVer = parseSemver(rule.min_version);
  if (!running || !minVer) return { action: 'preserve', warning: prior };

  if (semverLessThan(running, minVer)) {
    return {
      action: 'warn',
      warning: {
        network: actual,
        running_version: formatSemver(running),
        min_version: formatSemver(minVer),
        upgrade_url: rule.upgrade_url || '',
        guidance: rule.guidance || '',
        checked_at: nowSec,
      },
    };
  }
  return { action: 'clear', warning: null };
}

export function safeLocalStorage() {
  try {
    return globalThis.localStorage || null;
  } catch {
    return null;
  }
}

export function loadStoredWarning(storage, expectedNetwork) {
  if (!storage) return null;
  try {
    const raw = storage.getItem(storageKeyForNetwork(expectedNetwork));
    if (!raw) return null;
    const w = JSON.parse(raw);
    if (!w || typeof w !== 'object' || !w.network || !w.running_version || !w.min_version) return null;
    const exp = normalizeCoreNetwork(expectedNetwork);
    if (exp && normalizeCoreNetwork(w.network) !== exp) return null;
    return w;
  } catch {
    return null;
  }
}

export function saveStoredWarning(storage, expectedNetwork, warning) {
  if (!storage) return;
  const key = storageKeyForNetwork(expectedNetwork);
  try {
    if (!warning) storage.removeItem(key);
    else storage.setItem(key, JSON.stringify(warning));
  } catch {
    // Ignore storage quota or private-mode restrictions.
  }
}

export function shouldProbeLocalConnector(storage, expectedNetwork) {
  if (loadStoredWarning(storage, expectedNetwork)) return true;
  if (!storage) return false;
  try {
    return storage.getItem(CONNECTOR_CHOICE_KEY) === 'local';
  } catch {
    return false;
  }
}

function readCheckedSeq(storage, expectedNetwork) {
  if (!storage) return 0;
  try {
    const raw = storage.getItem(seqKeyForNetwork(expectedNetwork));
    const n = Number(raw);
    return Number.isSafeInteger(n) && n > 0 ? n : 0;
  } catch {
    return 0;
  }
}

function writeCheckedSeq(storage, expectedNetwork, seq) {
  if (!storage) return;
  try {
    storage.setItem(seqKeyForNetwork(expectedNetwork), String(seq));
  } catch {
    // Ignore storage quota or private-mode restrictions.
  }
}

/**
 * Runs a fresh local-node check, re-reading storage AFTER awaiting the probe.
 * Cross-tab serialization uses Web Locks when available (all modern browsers),
 * with a best-effort persisted per-network check generation fallback so
 * out-of-order probes do not overwrite newer confirmed state.
 */
export async function runLocalCompatCheck({ config, probeFn, storage, locks, nowMs = () => Date.now() }) {
  const expectedNetwork = normalizeCoreNetwork(config.expected_network || 'testnet');
  const rules = config.rules || {};
  const run = async () => {
    const startedAt = Math.max(nowMs(), readCheckedSeq(storage, expectedNetwork) + 1);
    let probe = null;
    try {
      probe = await probeFn();
    } catch {
      probe = null;
    }
    const latestPrev = loadStoredWarning(storage, expectedNetwork);
    const res = evaluateCoreCompat({ expectedNetwork, rules, prev: latestPrev, probe });
    if (res.action === 'preserve') {
      return latestPrev;
    }
    const latestSeq = readCheckedSeq(storage, expectedNetwork);
    if (startedAt <= latestSeq) {
      return latestPrev;
    }
    if (res.action === 'warn') {
      saveStoredWarning(storage, expectedNetwork, res.warning);
      writeCheckedSeq(storage, expectedNetwork, startedAt);
    } else if (res.action === 'clear') {
      saveStoredWarning(storage, expectedNetwork, null);
      writeCheckedSeq(storage, expectedNetwork, startedAt);
    }
    return res.warning;
  };

  const lockApi = locks !== undefined ? locks : (globalThis.navigator && globalThis.navigator.locks);
  if (lockApi && typeof lockApi.request === 'function') {
    return lockApi.request(`emissio-core-compat-${expectedNetwork}`, run);
  }
  return run();
}

function renderBanner(el, warning) {
  if (!el) return;
  if (!warning) {
    el.hidden = true;
    return;
  }
  const msg = el.querySelector('[data-compat-text]');
  const link = el.querySelector('[data-compat-link]');
  if (msg) {
    msg.textContent = `Your connected Sequentia Core (${warning.network}) is ${warning.running_version}; minimum compatible version is ${warning.min_version}. ${warning.guidance}`.trim();
  }
  if (link) {
    if (isSafeUpgradeURL(warning.upgrade_url)) {
      link.href = warning.upgrade_url;
      link.textContent = `Upgrade to v${warning.min_version} \u2192`;
      link.hidden = false;
    } else {
      link.hidden = true;
    }
  }
  el.hidden = false;
}

async function boot() {
  const el = document.getElementById('local-core-compat-banner');
  if (!el || !el.dataset.compatConfig) return;
  let config;
  try {
    config = JSON.parse(el.dataset.compatConfig);
  } catch {
    return;
  }
  const storage = safeLocalStorage();
  const expectedNetwork = normalizeCoreNetwork(config.expected_network || 'testnet');
  const cached = loadStoredWarning(storage, expectedNetwork);
  if (cached) renderBanner(el, cached);

  if (typeof globalThis.addEventListener === 'function') {
    globalThis.addEventListener('storage', (ev) => {
      if (ev && ev.key === storageKeyForNetwork(expectedNetwork)) {
        renderBanner(el, loadStoredWarning(storage, expectedNetwork));
      }
    });
  }

  // Only contact 127.0.0.1:7419 for visitors who selected the local connector or
  // already have a confirmed local warning to re-check after upgrading.
  if (!shouldProbeLocalConnector(storage, expectedNetwork)) return;

  const probeFn = async () => {
    const { localConnector } = await import('./shared/connectors.js');
    const c = localConnector();
    if (!(await c.available())) return null;
    return c.request('getNetwork', {});
  };

  const next = await runLocalCompatCheck({ config, probeFn, storage });
  renderBanner(el, next);
}

if (typeof document !== 'undefined') boot();
