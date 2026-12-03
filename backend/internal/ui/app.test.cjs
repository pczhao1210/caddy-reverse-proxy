const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const { runInNewContext } = require('node:vm');

function createApp() {
  const storage = new Map([['gatewayToken', 'valid-token']]);
  let factory;
  runInNewContext(readFileSync(join(__dirname, 'static/app.js'), 'utf8'), {
    navigator: { language: 'en' },
    document: { addEventListener: (_, callback) => callback() },
    Alpine: { data: (_, callback) => { factory = callback; } },
    localStorage: {
      getItem: (key) => storage.get(key),
      setItem: (key, value) => storage.set(key, value),
      removeItem: (key) => storage.delete(key)
    }
  });
  const app = factory();
  app.clearMessages = () => {};
  app.showAlert = (message) => { app.alert = message; };
  app.openLogin = () => { app.loginOpened = true; };
  app.translateBackendText = (text) => text;
  return { app, storage };
}

for (const committed of [false, true]) {
  test(`token rotation updates browser credentials only after commit: ${committed}`, async () => {
    const { app, storage } = createApp();
    const replacement = 'replacement-token-0123456789abcdef';
    app.systemForm.adminToken = replacement;
    app.setSettingsForms = () => {};
    app.refreshAll = async () => {};
    app.showNotice = () => { throw new Error('unexpected success notice'); };
    app.api = async () => {
      if (!committed) throw Object.assign(new Error('reload failed'), { status: 503 });
      return { settings: {}, reconcile: { caddyLoaded: true, error: 'Azure reconciliation failed' } };
    };
    await app.saveSystemSettings();
    assert.equal(app.token, committed ? replacement : 'valid-token');
    assert.equal(storage.get('gatewayToken'), app.token);
    assert.match(app.alert, committed ? /Azure reconciliation failed/ : /reload failed/);
    assert.equal(Boolean(app.loginOpened), false);
  });
}

for (const method of ['runAction', 'refreshAll', 'refreshLogs']) {
  for (const status of [401, 503]) {
    test(`${method}: ${status} only invalidates credentials for 401`, async () => {
      const { app, storage } = createApp();
      app.activeView = 'routes';
      const fail = async () => { throw Object.assign(new Error('service unavailable'), { status }); };
      app.api = fail;
      await app[method](method === 'runAction' ? fail : {});
      assert.equal(app.token, status === 401 ? '' : 'valid-token');
      assert.equal(storage.has('gatewayToken'), status !== 401);
      assert.equal(Boolean(app.loginOpened), status === 401);
      assert.equal(app.loginError, status === 401 ? 'The admin token is invalid' : '');
      assert.equal(app.activeView, 'routes');
      assert.equal(app.isActing, false);
      assert.equal(app.isRefreshing, false);
      assert.equal(app.logsLoading, false);
      if (status === 503) assert.match(app.alert, /service unavailable/);
    });
  }
}

test('historical certificates do not show a renewal warning in the summary', () => {
  const { app } = createApp();
  app.locale = 'zh-CN';
  const historical = { usage: 'covered', state: 'renewal_due' };
  assert.equal(app.certificateSummaryState(historical).className, '');
  assert.match(app.certificateSummaryState(historical).text, /历史/);
  assert.match(app.certificateState(historical).text, /预计/);
  app.setCertificateRuntime({ policyKnown: true, certificates: [historical, { usage: 'managed' }] });
  assert.equal(app.filteredCertificates()[0].usage, 'managed');
  app.certificateFilter = 'history';
  assert.equal(app.filteredCertificates().length, 1);
});

test('archive requires known runtime, unchanged form, and explicit confirmation', async () => {
  const { app } = createApp();
  app.configurationImportPending = () => false;
  app.$refs = { archiveCertificateDialog: { showModal() {}, close() {} } };
  const certificate = { id: 'opaque', fingerprintSha256: 'fingerprint', canArchive: true };
  assert.equal(app.canArchiveCertificate(certificate), false);
  app.certificateRuntime.policyKnown = true;
  app.certificateDirty = true;
  assert.equal(app.canArchiveCertificate(certificate), false);
  app.certificateDirty = false;
  const calls = [];
  app.api = async (path, options) => {
    calls.push({ path, options });
    return path.endsWith('archive') ? { directory: '/archive/materials' } : { runtime: { policyKnown: true, certificates: [] } };
  };
  app.requestArchiveCertificate(certificate);
  assert.equal(calls.length, 0);
  await app.confirmArchiveCertificate();
  assert.equal(calls[0].path, '/api/certificate/archive');
  assert.deepEqual(JSON.parse(calls[0].options.body), { id: 'opaque', fingerprintSha256: 'fingerprint', confirm: true });
  assert.equal(calls[1].path, '/api/certificate');
  assert.equal(app.certificateToArchive, null);
});
test('format inserts values literally, including replacement patterns', () => {
  const { app } = createApp();
  const value = "$& $1 $$ $` $' {error}";
  assert.equal(app.format('msg.certificateSaveFailed', { error: value }), `Certificate policy was saved, but Caddy reload failed: ${value}`);
});

test('Go zero time is treated as unset', () => {
  const { app } = createApp();
  const zero = '0001-01-01T00:00:00Z';
  assert.equal(app.isUnsetTime(zero), true);
  assert.equal(app.isUnsetTime('2026-01-02T03:04:05Z'), false);
  assert.equal(app.formatDate(zero), '-');
  app.status = { lastReconcile: { startedAt: zero, finishedAt: zero, caddyLoaded: false } };
  assert.equal(app.caddyLoadedText(), 'Not reconciled');
  assert.equal(app.dashboardActions().some((action) => action.command === 'reconcile'), false);
  assert.equal(app.reconcileDetails().find((detail) => detail.label === 'Finished').value, '-');
  app.status.lastReconcile.finishedAt = '2026-01-02T03:04:05Z';
  assert.equal(app.caddyLoadedText(), 'Failed');
  assert.equal(app.dashboardActions().some((action) => action.command === 'reconcile'), true);
});

test('max request body MiB converts to whole bytes and rejects invalid values', async () => {
  const { app } = createApp();
  const bodies = [];
  app.refreshAll = async () => {};
  app.api = async (_, options) => {
    bodies.push(JSON.parse(options.body).security.maxRequestBodyBytes);
    return { settings: {}, reconcile: { caddyLoaded: true } };
  };
  for (const value of [1.5, 0.1, 1.4305115, 0]) {
    app.securityForm.maxRequestBodyMiB = value;
    await app.saveSecuritySettings();
  }
  assert.deepEqual(bodies, [1572864, 104858, 1500000, 0]);
  for (const value of [-1, null, '', 'abc']) {
    app.alert = '';
    app.securityForm.maxRequestBodyMiB = value;
    await app.saveSecuritySettings();
    assert.match(app.alert, /Maximum request body/);
  }
  assert.equal(bodies.length, 4);
  app.setSettingsForms({ security: { maxRequestBodyBytes: 1500000 } }, { security: true });
  assert.equal(app.securityForm.maxRequestBodyMiB, 1.4305115);
  app.setSettingsForms({ security: { maxRequestBodyBytes: 10485760 } }, { security: true });
  assert.equal(app.securityForm.maxRequestBodyMiB, 10);
});

test('refresh keeps dirty security and system forms until saved or discarded', async () => {
  const { app } = createApp();
  const settings = {
    deploymentMode: 'azure-vm',
    security: { enabled: true, maxRequestBodyBytes: 1048576, deniedMethods: ['TRACE'] },
    protectedRoutes: { allowBearerToken: true, allowAdminTokenHeader: true }
  };
  app.api = async (path) => (path === '/api/settings' ? settings : path === '/api/discovery/containers' ? { containers: [] } : {});
  app.securityForm.deniedMethodsText = 'TRACE\nPUT';
  app.markSecurityDirty();
  app.systemForm.azureSubscriptionId = 'typed-subscription';
  app.markSystemDirty();
  await app.refreshAll();
  assert.equal(app.securityForm.deniedMethodsText, 'TRACE\nPUT');
  assert.equal(app.systemForm.azureSubscriptionId, 'typed-subscription');
  assert.equal(app.settings, settings);
  app.discardSystemChanges();
  assert.equal(app.systemDirty, false);
  assert.equal(app.systemForm.deploymentMode, 'azure-vm');
  assert.equal(app.securityDirty, true);
  app.api = async (path) => {
    if (path === '/api/settings/security') return { settings, reconcile: { caddyLoaded: true } };
    return path === '/api/settings' ? settings : path === '/api/discovery/containers' ? { containers: [] } : {};
  };
  await app.saveSecuritySettings();
  assert.equal(app.securityDirty, false);
  assert.equal(app.securityForm.deniedMethodsText, 'TRACE');
});

test('clearSession signs out only the stored credential and opens login', () => {
  const { app, storage } = createApp();
  app.clearSession();
  assert.equal(app.token, '');
  assert.equal(storage.has('gatewayToken'), false);
  assert.equal(app.loginError, 'The admin token is invalid');
  assert.equal(app.loginOpened, true);
});

for (const succeeds of [false, true]) {
  test(`earlier renewal keeps the previous ratio unless saved: ${succeeds}`, async () => {
    const { app } = createApp();
    app.refreshAll = async () => {};
    app.api = async (_, options) => {
      if (!succeeds) throw Object.assign(new Error('service unavailable'), { status: 503 });
      return { certificate: JSON.parse(options.body), reconcile: { caddyLoaded: true } };
    };
    app.certificateForm.renewalWindowRatio = 1 / 3;
    await app.enableEarlyRenewal();
    assert.equal(app.certificateForm.renewalWindowRatio, succeeds ? 0.5 : 1 / 3);
    if (!succeeds) assert.match(app.alert, /service unavailable/);
  });
}

test('new admin tokens must follow the token policy before saving', async () => {
  const { app } = createApp();
  let calls = 0;
  app.api = async () => { calls += 1; return {}; };
  for (const token of ['short-token', 'a'.repeat(31) + '+', 'b'.repeat(513)]) {
    app.alert = '';
    app.systemForm.adminToken = token;
    await app.saveSystemSettings();
    assert.match(app.alert, /32–512 characters/);
  }
  assert.equal(calls, 0);
  assert.equal(app.token, 'valid-token');
});

test('bind suggestions only apply to the port they were calculated for', () => {
  const { app } = createApp();
  const container = {
    id: 'c1',
    name: 'app',
    ports: [{ privatePort: 8080, type: 'tcp' }, { privatePort: 9090, type: 'tcp' }],
    bindPolicy: { canBind: false, mode: 'published-port', gatewayNetworks: ['edge'], suggestedUpstream: 'http://host.docker.internal:18080' }
  };
  app.ensureBindForm(container);
  app.bindForms.c1.port = 8080;
  assert.equal(app.canUseSuggestedRoute(container), true);
  assert.match(app.bindHint(container), /host\.docker\.internal:18080/);
  app.bindForms.c1.port = 9090;
  assert.equal(app.canUseSuggestedRoute(container), false);
  assert.doesNotMatch(app.bindHint(container), /18080/);
  assert.match(app.bindHint(container), /port 8080 only/);
  app.useSuggestedRoute(container);
  assert.equal(app.listenerForm.name, '');
});

test('logs refresh runs during other actions and keeps previous entries', async () => {
  const { app } = createApp();
  const previous = [{ time: '2026-01-01T00:00:00Z', source: 'audit', level: 'info', message: 'route.created' }];
  app.logEntries = previous;
  app.logsLoaded = true;
  app.isActing = true;
  const releases = [];
  app.api = () => new Promise((resolve) => { releases.push(resolve); });
  const pending = app.refreshLogs(false);
  assert.equal(app.logsLoading, true);
  assert.equal(app.logEntries, previous);
  releases.forEach((release) => release({ entries: [] }));
  await pending;
  assert.equal(app.logsLoading, false);
});

test('index.html runs init once and shows containers alongside discovery warnings', () => {
  const html = readFileSync(join(__dirname, 'static/index.html'), 'utf8');
  assert.doesNotMatch(html, /x-init="init\(\)"/);
  const row = html.match(/<template x-for="container in containers"[^>]*>\s*<tr([^>]*)>/);
  assert.ok(row, 'container row template not found');
  assert.doesNotMatch(row[1], /discoveryWarning/);
  assert.match(html, /translateBackendText\(container\.routeWarning\)/);
  assert.doesNotMatch(html, /x-show="!discoveryWarning"/);
});
