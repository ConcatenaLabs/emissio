import test from 'node:test';
import assert from 'node:assert/strict';
import {
  CONNECTOR_CHOICE_KEY,
  evaluateCoreCompat,
  isSafeUpgradeURL,
  loadStoredWarning,
  parseCoreVersion,
  runLocalCompatCheck,
  saveStoredWarning,
  shouldProbeLocalConnector,
  storageKeyForNetwork,
} from '../static/node-compat.js';

const RULES = {
  testnet: {
    network: 'testnet',
    min_version: '25.3.2',
    upgrade_url: 'https://sequentiatestnet.com/download/core/',
    guidance: 'Upgrade Sequentia Core on testnet to 25.3.2 or newer.',
  },
};

function makeStorage() {
  const m = new Map();
  let writes = 0;
  let deletes = 0;
  return {
    getItem: (k) => (m.has(k) ? m.get(k) : null),
    setItem: (k, v) => { writes++; m.set(k, String(v)); },
    removeItem: (k) => { deletes++; m.delete(k); },
    stats: () => ({ writes, deletes }),
  };
}

test('local compat check handles incompatible, unreachable/disconnect, wrong-network, upgraded, and compatible cases', async () => {
  const storage = makeStorage();
  const config = { expected_network: 'testnet', rules: RULES };
  const key = storageKeyForNetwork('testnet');

  // 1. Unreachable initially -> no warning shown or stored, zero storage writes.
  const w0 = await runLocalCompatCheck({
    config,
    storage,
    probeFn: async () => { throw new Error('ECONNREFUSED'); },
  });
  assert.equal(w0, null);
  assert.equal(storage.getItem(key), null);
  assert.deepEqual(storage.stats(), { writes: 0, deletes: 0 });

  // 2. Incompatible testnet Core (25.2.7 < 25.3.2) -> confirmed warning stored and shown.
  const w1 = await runLocalCompatCheck({
    config,
    storage,
    probeFn: async () => ({
      network: 'sequentia-testnet',
      core: { version: 250207, subversion: '/Sequentia Core:25.2.7/' },
    }),
  });
  assert.ok(w1);
  assert.equal(w1.network, 'testnet');
  assert.equal(w1.running_version, '25.2.7');
  assert.equal(w1.min_version, '25.3.2');
  assert.ok(storage.getItem(key));

  // 3. Disconnect / unreachable / older connector without `core` -> warning persists, no storage mutation.
  const statsBefore = storage.stats();
  for (const probeFn of [
    async () => null,
    async () => { throw new Error('daemon stopped'); },
    async () => ({ network: 'sequentia-testnet', genesis: 'aa'.repeat(32) }), // older sequentia-connect without core
  ]) {
    const w = await runLocalCompatCheck({ config, storage, probeFn });
    assert.ok(w);
    assert.equal(w.running_version, '25.2.7');
  }
  assert.deepEqual(storage.stats(), statsBefore, 'inconclusive probes must never write or delete storage');

  // 4. Wrong network (mainnet 25.3.2) -> must NOT clear a confirmed testnet warning.
  const w3 = await runLocalCompatCheck({
    config,
    storage,
    probeFn: async () => ({
      network: 'main',
      core: { version: 250302, subversion: '/Sequentia Core:25.3.2/' },
    }),
  });
  assert.ok(w3);
  assert.equal(w3.network, 'testnet');
  assert.equal(w3.running_version, '25.2.7');

  // 5. Fresh check after upgrade on testnet (25.3.2) -> warning clears from state and storage.
  const w4 = await runLocalCompatCheck({
    config,
    storage,
    probeFn: async () => ({
      network: 'sequentia-testnet',
      core: { version: 250302, subversion: '/Sequentia Core:25.3.2/' },
    }),
  });
  assert.equal(w4, null);
  assert.equal(storage.getItem(key), null);
});

test('concurrent tabs and network-config changes cannot erase or resurrect confirmed warnings', async () => {
  const storage = makeStorage();
  const config = { expected_network: 'testnet', rules: RULES };

  // Tab A starts probing while storage is empty; Tab B confirms incompatibility
  // while A is in flight; A's probe fails -> must NOT delete Tab B's warning.
  let resolveA;
  const tabA = runLocalCompatCheck({
    config,
    storage,
    probeFn: () => new Promise((r) => { resolveA = r; }),
  });
  await runLocalCompatCheck({
    config,
    storage,
    probeFn: async () => ({ network: 'sequentia-testnet', core: { version: 250207 } }),
  });
  resolveA(null);
  const resA = await tabA;
  assert.ok(resA, 'failed tab A probe must observe and preserve tab B confirmed warning');
  assert.equal(resA.running_version, '25.2.7');
  assert.ok(loadStoredWarning(storage, 'testnet'));

  // Tab C starts probing while warning is stored; Tab D confirms upgrade and clears;
  // Tab C fails -> must NOT resurrect the cleared warning.
  let resolveC;
  const tabC = runLocalCompatCheck({
    config,
    storage,
    probeFn: () => new Promise((r) => { resolveC = r; }),
  });
  await runLocalCompatCheck({
    config,
    storage,
    probeFn: async () => ({ network: 'sequentia-testnet', core: { version: 250302 } }),
  });
  resolveC(null);
  const resC = await tabC;
  assert.equal(resC, null, 'failed tab C probe must not resurrect warning cleared by tab D');
  assert.equal(loadStoredWarning(storage, 'testnet'), null);

  // Out-of-order concurrent conclusive probes (without Web Locks):
  // Order 1: Tab E starts incompatible probe at t=1000; Tab F confirms upgrade at t=2000;
  // Tab E's stale incompatible result arrives later -> must NOT recreate the warning.
  const orderStorage = makeStorage();
  let resolveE;
  const tabE = runLocalCompatCheck({
    config,
    storage: orderStorage,
    locks: null,
    nowMs: () => 1000,
    probeFn: () => new Promise((r) => { resolveE = r; }),
  });
  await runLocalCompatCheck({
    config,
    storage: orderStorage,
    locks: null,
    nowMs: () => 2000,
    probeFn: async () => ({ network: 'sequentia-testnet', core: { version: 250302 } }),
  });
  resolveE({ network: 'sequentia-testnet', core: { version: 250207 } });
  assert.equal(await tabE, null, 'stale incompatible probe must not overwrite newer confirmed clear');
  assert.equal(loadStoredWarning(orderStorage, 'testnet'), null);

  // Order 2: Tab G starts compatible probe at t=3000; Tab H confirms incompatibility at t=4000;
  // Tab G's stale compatible result arrives later -> must NOT clear the newer confirmed warning.
  let resolveG;
  const tabG = runLocalCompatCheck({
    config,
    storage: orderStorage,
    locks: null,
    nowMs: () => 3000,
    probeFn: () => new Promise((r) => { resolveG = r; }),
  });
  await runLocalCompatCheck({
    config,
    storage: orderStorage,
    locks: null,
    nowMs: () => 4000,
    probeFn: async () => ({ network: 'sequentia-testnet', core: { version: 250207 } }),
  });
  resolveG({ network: 'sequentia-testnet', core: { version: 250302 } });
  const resG = await tabG;
  assert.ok(resG && resG.running_version === '25.2.7', 'stale compatible probe must not clear newer confirmed warning');
  assert.ok(loadStoredWarning(orderStorage, 'testnet'));

  // Per-network storage isolation: mainnet check does not erase a stored testnet warning.
  saveStoredWarning(storage, 'testnet', {
    network: 'testnet', running_version: '25.2.7', min_version: '25.3.2', upgrade_url: '', guidance: '',
  });
  await runLocalCompatCheck({
    config: { expected_network: 'mainnet', rules: RULES },
    storage,
    probeFn: async () => null,
  });
  assert.ok(loadStoredWarning(storage, 'testnet'), 'mainnet probe must not erase stored testnet warning');
});

test('per-network rules, strict version parsing, URL safety, and loopback probe opt-in guard', () => {
  // Wrong network (regtest 25.2.7) does not trigger testnet 25.3.2 warning.
  assert.deepEqual(
    evaluateCoreCompat({
      expectedNetwork: 'testnet',
      rules: RULES,
      prev: null,
      probe: { network: 'elementsregtest', core: { version: 250207, subversion: '/Sequentia Core:25.2.7/' } },
    }),
    { action: 'preserve', warning: null },
  );

  // Mainnet with no mainnet rule does not inherit testnet's 25.3.2 cutoff,
  // and absence of a rule preserves a prior warning instead of clearing unconfirmed.
  assert.deepEqual(
    evaluateCoreCompat({
      expectedNetwork: 'mainnet',
      rules: RULES,
      prev: null,
      probe: { network: 'main', core: { version: 250207, subversion: '/Sequentia Core:25.2.7/' } },
    }),
    { action: 'preserve', warning: null },
  );
  const prevMainnet = { network: 'mainnet', running_version: '25.2.7', min_version: '26.0.0' };
  assert.deepEqual(
    evaluateCoreCompat({
      expectedNetwork: 'mainnet',
      rules: RULES,
      prev: prevMainnet,
      probe: { network: 'main', core: { version: 260000, subversion: '/Sequentia Core:26.0.0/' } },
    }),
    { action: 'preserve', warning: prevMainnet },
  );

  // Compatible testnet node (25.3.2) returns explicit clear.
  assert.deepEqual(
    evaluateCoreCompat({
      expectedNetwork: 'testnet',
      rules: RULES,
      prev: null,
      probe: { network: 'sequentia-testnet', core: { version: 250302, subversion: '/Sequentia Core:25.3.2/' } },
    }),
    { action: 'clear', warning: null },
  );

  // Strict version parser: valid integer & BIP14 subversions accepted; negative/malformed rejected.
  assert.deepEqual(parseCoreVersion(250302, ''), { major: 25, minor: 3, patch: 2 });
  assert.deepEqual(parseCoreVersion(0, '/Emissio-abc:25.2.7/'), { major: 25, minor: 2, patch: 7 });
  assert.deepEqual(parseCoreVersion(null, '/Sequentia Core:25.3.2(comment)/'), { major: 25, minor: 3, patch: 2 });
  assert.equal(parseCoreVersion(-1, '/Sequentia Core:25.3.2/'), null);
  assert.equal(parseCoreVersion(0, '/Sequentia Core:25.3.2garbage'), null);
  assert.equal(parseCoreVersion(0, `/Sequentia Core:${'9'.repeat(400)}.0.0/`), null);

  assert.equal(isSafeUpgradeURL('https://sequentiatestnet.com/download/core/'), true);
  assert.equal(isSafeUpgradeURL('javascript:alert(1)'), false);

  // Loopback probe only fires when visitor chose `local` or has a stored warning to re-check.
  const storage = makeStorage();
  assert.equal(shouldProbeLocalConnector(storage, 'testnet'), false);
  storage.setItem(CONNECTOR_CHOICE_KEY, 'webwallet');
  assert.equal(shouldProbeLocalConnector(storage, 'testnet'), false);
  storage.setItem(CONNECTOR_CHOICE_KEY, 'local');
  assert.equal(shouldProbeLocalConnector(storage, 'testnet'), true);
  storage.setItem(CONNECTOR_CHOICE_KEY, 'webwallet');
  saveStoredWarning(storage, 'testnet', {
    network: 'testnet', running_version: '25.2.7', min_version: '25.3.2',
  });
  assert.equal(shouldProbeLocalConnector(storage, 'testnet'), true);
});
