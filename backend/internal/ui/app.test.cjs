const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const { runInNewContext } = require('node:vm');

const consoleScripts = ['i18n.js', 'app.js'].map(name => readFileSync(join(__dirname, 'static', name), 'utf8')).join('\n');

function createApp({ signedIn = true, storage = new Map(), fetch } = {}) {
  let factory;
  runInNewContext(consoleScripts, {
    navigator: { language: 'en' },
    document: { documentElement: {}, addEventListener: (_, callback) => callback() },
    window: { scrollTo() {} }, fetch, URL,
    Alpine: { data: (_, callback) => { factory = callback; } },
    localStorage: {
      getItem: (key) => storage.get(key),
      setItem: (key, value) => storage.set(key, value),
      removeItem: (key) => storage.delete(key)
    }
  });
  const app = factory();
  if (signedIn) app.token = 'valid-token';
  app.$refs = { pageHeading: { focus() {} }, reviewDialog: {
    showModal() { this.open = true; }, close() { this.open = false; }
  } };
  app.$nextTick = (fn) => queueMicrotask(fn);
  app.$watch = () => {};
  app.openLogin = () => { app.loginOpened = true; };
  app.closeLogin = () => { app.loginOpened = false; };
  return { app, storage };
}

function http(status, json) {
  return { status, ok: status >= 200 && status < 300, statusText: String(status), text: async () => JSON.stringify(json) };
}

function deferred() {
  let resolve;
  const promise = new Promise((release) => { resolve = release; });
  return { promise, resolve };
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
    assert.equal(storage.has('gatewayToken'), false);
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
      assert.equal(storage.has('gatewayToken'), false);
      assert.equal(Boolean(app.loginOpened), status === 401);
      assert.equal(app.loginError, status === 401 ? 'The admin token is invalid' : '');
      assert.equal(app.activeView, status === 401 ? 'dashboard' : 'routes');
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

test('switching from a custom CA to Let’s Encrypt clears the hidden directory before saving', async () => {
  const { app } = createApp();
  app.setCertificateForm({ issuer: 'custom', caDirectory: 'https://custom.example.test/acme' });
  app.certificateForm.issuer = 'letsencrypt';
  app.normalizeCertificateIssuerForm();
  let submitted;
  app.api = async (_, options) => {
    submitted = JSON.parse(options.body);
    return { certificate: submitted, reconcile: { caddyLoaded: true } };
  };
  app.refreshAll = async () => {};
  await app.saveCertificate();
  assert.equal(submitted.issuer, 'letsencrypt');
  assert.equal(submitted.caDirectory, '');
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
  assert.equal(app.dashboardActions().some((action) => action.command === 'retry'), false);
  assert.equal(app.reconcileDetails().find((detail) => detail.label === 'Finished').value, '-');
  app.status.lastReconcile.finishedAt = '2026-01-02T03:04:05Z';
  assert.equal(app.caddyLoadedText(), 'Failed');
  assert.equal(app.dashboardActions().some((action) => action.command === 'retry'), true);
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

test('clearSession clears authenticated state, draft secrets, selected files and dialogs', () => {
  const { app, storage } = createApp();
  app.token = app.loginToken = app.systemForm.adminToken = app.certificateForm.azureClientSecret = 'private-input';
  app.azurePermissionCheck = app.certificateToArchive = app.review = { marker: 'private-state' };
  app.activeView = 'logs';
  app.logQuery = app.configurationFileName = 'sensitive-name';
  app.logEntries = app.containers = [{ marker: 'old-session' }];
  app.status = { routes: [{ headers: { custom: 'private-input' } }] };
  app.$refs.configurationImportInput = { value: 'old.zip' };
  app.$refs.reviewDialog.showModal();
  app.$root = { querySelectorAll: (selector) => selector.startsWith('dialog') ? [app.$refs.reviewDialog] : [] };
  app.clearSession();
  assert.equal(app.token, '');
  assert.equal(storage.has('gatewayToken'), false);
  for (const value of [app.loginToken, app.systemForm.adminToken, app.certificateForm.azureClientSecret, app.logQuery, app.configurationFileName, app.$refs.configurationImportInput.value]) assert.equal(value, '');
  for (const value of [app.status, app.review, app.azurePermissionCheck, app.certificateToArchive]) assert.equal(value, null);
  assert.equal(app.logEntries.length + app.containers.length, 0);
  assert.equal(app.$refs.reviewDialog.open, false);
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

test('default routing activity shows reviewed changes but not unrelated audit events', () => {
  const { app } = createApp();
  const routing = ['routing.apply', 'routing.rollback', 'routing.discard'];
  app.logEntries = [...routing, 'settings.system.update'].map(message => ({ source: 'audit', message }));
  assert.deepEqual(app.filteredLogEntries().map(entry => entry.message), routing);
  app.logQuery = 'rollback';
  assert.deepEqual(app.filteredLogEntries().map(entry => entry.message), ['routing.rollback']);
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

test('a running discoverer still warns about stale Docker inventory', () => {
  const { app } = createApp();
  app.status = { docker: { enabled: true, active: true }, lastReconcile: { discoveryWarning: 'Docker discovery failed; using the last successful sample' } };
  app.locale = 'zh-CN';
  assert.match(app.dashboardActions().find(item => item.view === 'discovery').text, /上次成功采样/);
  app.status.lastReconcile = {};
  assert.ok(!app.dashboardActions().some(item => item.view === 'discovery'));
});

test('a legacy stored credential is removed; login is memory-only even when retrying a 503', async () => {
  const storage = new Map([['gatewayToken', 'legacy-value'], ['gatewayLocale', 'zh-CN']]);
  const calls = [];
  let unavailable = true;
  const { app } = createApp({ signedIn: false, storage, fetch: async (path, options) => {
    calls.push([path, options.headers.Authorization]);
    return unavailable ? http(503, { error: 'temporarily unavailable' }) : http(200, {});
  } });
  app.init();
  await Promise.resolve();
  assert.equal(app.token, '');
  assert.equal(app.loginToken, '');
  assert.equal(storage.has('gatewayToken'), false);
  assert.equal(app.locale, 'zh-CN');
  assert.deepEqual(calls, []);
  app.loginToken = 'entered-here';
  await app.login();
  assert.equal(app.loginOpened, true);
  assert.equal(app.loginToken, 'entered-here');
  assert.match(app.loginError, /temporarily unavailable/);
  unavailable = false;
  await app.login();
  assert.equal(app.loginOpened, false);
  assert.equal(app.token, 'entered-here');
  assert.equal(app.loginToken, '');
  assert.deepEqual([...storage.keys()], ['gatewayLocale']);
  assert.deepEqual(calls.map(([path]) => path), ['/api/status', '/api/status', '/api/settings']);
  assert.ok(calls.every(([, header]) => header === 'Bearer entered-here'));
});

for (const lateStatus of [200, 401]) {
  test(`late ${lateStatus} from an old session cannot repopulate state or sign out a new login`, async () => {
    const lateAction = deferred(), lateSettings = deferred();
    let first = true;
    const { app } = createApp({ fetch: (path) => {
      if (path === '/api/settings/azure/permissions') return lateAction.promise;
      if (first && path === '/api/settings') { first = false; return lateSettings.promise; }
      if (first && path === '/api/status') return http(401, {});
      return http(200, path === '/api/status' ? { profile: 'new session' } : {});
    } });
    const oldAction = app.checkAzurePermissions();
    const oldRefresh = app.refreshAll();
    await new Promise(setImmediate);
    assert.equal(app.token, '', 'do not wait for the other refresh request to finish');
    app.loginToken = 'valid-token'; // Even reusing the same token creates a different session.
    await app.login();
    lateAction.resolve(http(lateStatus, { privateResult: 'stale' }));
    lateSettings.resolve(http(200, { deploymentMode: 'stale' }));
    await Promise.all([oldRefresh, oldAction]);
    assert.equal(app.token, 'valid-token');
    assert.equal(app.loginOpened, false);
    assert.equal(app.azurePermissionCheck, null);
    assert.equal(app.status.profile, 'new session');
    assert.notEqual(app.systemForm.deploymentMode, 'stale');
    assert.equal(app.alert, '');
  });
}

test('dashboard refresh is cheap; each expensive view loads only its own detail', async () => {
  const { app } = createApp();
  const paths = [];
  app.api = async (path) => { paths.push(path); return {}; };
  await app.refreshCurrentView();
  await app.setActiveView('routes');
  assert.deepEqual(paths.splice(0), ['/api/status', '/api/settings']);
  await app.setActiveView('certificates');
  assert.deepEqual(paths.splice(0), ['/api/certificate']);
  app.certificateForm.email = 'unsaved@example.test';
  app.markCertificateDirty();
  await app.refreshCertificateStatus();
  assert.equal(app.certificateForm.email, 'unsaved@example.test');
  assert.deepEqual(paths.splice(0), ['/api/certificate']);
  await app.setActiveView('discovery');
  assert.deepEqual(paths.splice(0), ['/api/discovery/containers']);
  await app.setActiveView('logs');
  assert.deepEqual(paths.splice(0), ['/api/logs?limit=500', '/api/audit?limit=200']);
  await app.setActiveView('dashboard');
  assert.deepEqual(paths, ['/api/status', '/api/settings']);
});

test('a late 401 from the previous view cannot interrupt an in-flight token rotation', async () => {
  const certificate = deferred(), rotation = deferred();
  const { app } = createApp({ fetch: (path) => {
    if (path === '/api/certificate') return certificate.promise;
    if (path === '/api/settings/system') return rotation.promise;
    return http(200, {});
  } });
  const previous = app.setActiveView('certificates');
  await app.setActiveView('settings');
  const replacement = 'replacement-token-0123456789abcdef';
  app.systemForm.adminToken = replacement;
  const saving = app.saveSystemSettings();
  certificate.resolve(http(401, {}));
  await previous;
  assert.equal(app.token, 'valid-token');
  assert.equal(app.isActing, true);
  rotation.resolve(http(200, { settings: {}, reconcile: { caddyLoaded: true, committed: true } }));
  await saving;
  assert.equal(app.token, replacement);
  assert.equal(Boolean(app.loginOpened), false);
});

test('live probes stay visible through edits; retry with a draft reconciles applied only', async () => {
  const { app } = createApp();
  const checkedAt = '2026-12-01T10:00:00Z';
  app.status = {
    routingChangesPending: true, routing: { changeCount: 1, appliedRevision: 0, ruleStates: { existing: 'changed', new: 'added' } },
    lastReconcile: { finishedAt: checkedAt, committed: true, caddyLoaded: true, azure: { error: 'denied' },
      routeHealth: [{ routeId: 'existing', host: 'example.test', healthy: false, checkedAt, error: 'HTTP 503' }] }
  };
  const existing = { id: 'existing', enabled: false };
  assert.equal(app.routingRuleDraft(existing).text, 'Changed');
  assert.equal(app.routingRuleHealth(existing).text, 'Unhealthy');
  assert.equal(app.routingRuleHealth(existing).detail, 'HTTP 503');
  assert.equal(app.routingRuleHealth(existing).checkedAt, checkedAt);
  assert.equal(app.routingRuleHealth({ id: 'new' }).text, 'Not serving');
  const actions = app.dashboardActions();
  const retry = actions.find((action) => action.command === 'retry');
  assert.match(retry.text, /committed.+cloud/);
  assert.ok(actions.some((action) => action.command === 'review'));
  assert.ok(actions.some((action) => action.text.includes('example.test')));
  assert.ok(app.reconcileDetails().every((detail) => !/DNS|NSG|Azure/.test(detail.label)));
  const calls = [];
  app.api = async (path, options) => { calls.push([path, options.method, options.body]); return { caddyLoaded: true }; };
  app.refreshAll = async () => {};
  await app.runDashboardAction(retry);
  assert.deepEqual(calls, [['/api/reconcile/retry', 'POST', undefined]]);
  assert.ok(app.routingChangesPending());
});

test('overview and rule cards use confirmed probes, never a failed attempt or ambiguous sample', () => {
  const { app } = createApp();
  const rule = { id: 'existing', enabled: true };
  const checkedAt = '2026-12-01T10:00:00Z';
  app.status = {
    runtime: { routeHealth: [{ routeId: rule.id, host: 'serving.test', healthy: false, checkedAt }] },
    lastReconcile: { caddyLoaded: false, finishedAt: '2026-12-01T11:00:00Z', routeHealth: [{ routeId: rule.id, healthy: true }] }
  };
  assert.equal(app.routingRuleHealth(rule).text, 'Unhealthy');
  assert.equal(app.healthSampleTime(), checkedAt);
  assert.ok(app.dashboardActions().some((action) => action.text.includes('serving.test')));
  app.status.runtime.routeHealth = null;
  assert.equal(app.routingRuleHealth(rule).text, 'Unknown');
  assert.equal(app.healthSampleTime(), '');
  assert.ok(app.dashboardActions().every((action) => !action.text.includes('serving.test')));
  delete app.status.runtime.routeHealth;
  assert.equal(app.routingRuleHealth(rule).text, 'Healthy', 'old-server fallback only when the field is absent');
});

test('an incomplete inventory is unknown even with a scan timestamp; an empty known sample is not an alert', () => {
  const { app } = createApp();
  const scanned = '2026-12-01T10:00:00Z';
  app.status = { runtime: { certificateScannedAt: scanned } };
  let action = app.dashboardActions().find((item) => item.view === 'certificates');
  assert.match(action.text, /alerts are unknown/);
  assert.equal(action.time, scanned);
  app.status.runtime.certificateAlerts = [];
  assert.equal(app.dashboardActions().some((item) => item.view === 'certificates'), false);
  app.status.runtime.certificateAlerts = [{ subjects: ['tls.test'], state: 'expired', notAfter: scanned }];
  action = app.dashboardActions().find((item) => item.view === 'certificates');
  assert.match(action.text, /tls\.test: Expired/);
});

test('stale preview cannot publish, and a fresh review must be explicitly confirmed', async () => {
  const { app } = createApp();
  app.status = { routingChangesPending: true, routing: { changeCount: 1, previousRevision: 0 } };
  app.refreshAll = async () => {};
  const calls = [];
  let readCount = 0;
  app.api = async (path, options) => {
    calls.push([path, options ? JSON.parse(options.body) : null]);
    if (!options) return { mode: 'apply', reviewId: 'review-' + ++readCount, desiredRevision: 4, appliedRevision: 3, changes: [], network: { portsAdded: [8443] } };
    if (readCount === 1) throw Object.assign(new Error(), { status: 409 });
    return { committed: true, caddyLoaded: true, error: 'cloud synchronization failed', azure: { enabled: true } };
  };
  await app.openReview('rollback');
  assert.equal(calls.length, 0);
  await app.openReview('apply');
  assert.equal(app.networkImpact()[0].value, '8443');
  await app.confirmReview();
  assert.equal(app.review, null);
  assert.match(app.reviewError, /fresh preview/);
  await app.confirmReview();
  await app.loadReview();
  assert.equal(app.$refs.reviewDialog.open, true);
  assert.equal(calls.length, 3);
  await app.confirmReview();
  assert.deepEqual(calls, [
    ['/api/changes?mode=apply', null], ['/api/changes/apply', { mode: 'apply', reviewId: 'review-1' }],
    ['/api/changes?mode=apply', null], ['/api/changes/apply', { mode: 'apply', reviewId: 'review-2' }]
  ]);
  assert.match(app.alert, /Caddy: Loaded.+revision: committed.+Cloud: synchronization incomplete/);
  assert.equal(app.$refs.reviewDialog.open, false);
});

test('rollback can review revision zero; cancelling a slow preview restores focus without a write', async () => {
  const { app } = createApp();
  app.status = { routing: { appliedRevision: 1, previousRevision: 0 } };
  const opener = { isConnected: true, getClientRects: () => [1], focus() { this.focused = true; } };
  const pending = deferred(), paths = [];
  app.api = (path) => { paths.push(path); return pending.promise; };
  const opened = app.openReview('rollback', opener);
  app.closeReview();
  pending.resolve({ mode: 'rollback', reviewId: 'cancelled' });
  await opened;
  await app.confirmReview();
  assert.equal(app.review, null);
  assert.equal(opener.focused, true);
  assert.deepEqual(paths, ['/api/changes?mode=rollback']);
  app.refreshAll = async () => {};
  const posts = [];
  app.api = async (_, options) => {
    if (!options) return { mode: 'rollback', reviewId: 'confirmed', desiredRevision: 1, appliedRevision: 1 };
    posts.push(JSON.parse(options.body));
    return { caddyLoaded: false, committed: false, runtimeUnconfirmed: true };
  };
  await app.openReview('rollback', opener);
  await app.confirmReview(true);
  assert.deepEqual(posts, []);
  await app.confirmReview();
  assert.deepEqual(posts, [{ mode: 'rollback', reviewId: 'confirmed' }]);
  assert.match(app.alert, /Runtime unconfirmed.+not committed.+not run/);
});

test('a non-route import can be discarded only after reviewing and confirming', async () => {
  const { app } = createApp();
  app.status = { configurationImportPending: true, routing: { changeCount: 1, previousRevision: 0 } };
  const calls = [];
  app.api = async (path, options) => {
    calls.push([path, options ? JSON.parse(options.body) : null]);
    if (options) return { discarded: true, pendingApply: true };
    return { mode: 'apply', reviewId: 'zip', importPending: true, desiredRevision: 2, appliedRevision: 2,
      changes: [{ id: 'deploymentMode', name: 'deploymentMode', kind: 'settings', action: 'changed' }] };
  };
  app.refreshAll = async () => { app.status = { routingChangesPending: true }; };
  app.certificateDirty = true;
  app.certificateForm.azureClientSecret = 'unsaved-import-input';
  await app.openReview('apply');
  assert.equal(app.changeName(app.review.changes[0]), 'Deployment mode after restart');
  await app.confirmReview(true);
  assert.equal(calls.length, 1);
  app.askDiscard();
  await app.confirmReview(true);
  assert.deepEqual(calls[1], ['/api/changes/discard', { mode: 'apply', reviewId: 'zip' }]);
  assert.match(app.notice, /previous local draft was restored/);
  assert.equal(app.certificateDirty, false);
  assert.equal(app.certificateForm.azureClientSecret, '');
  assert.equal(app.canRollback(), false);
});

test('log details and search text exclude arbitrary headers, fields and query values', () => {
  const { app } = createApp();
  const fields = { request: { host: 'edge.test', uri: '/service?key=private-marker', headers: { 'X-Foo': ['private-marker'] } }, extra: 'private-marker', status: 200 };
  const entry = { source: 'http.log.access', message: '', fields };
  assert.match(app.logFields(fields), /"status": 200/);
  assert.match(app.logMessage(entry), /edge\.test\/service/);
  assert.doesNotMatch(app.logFields(fields) + app.logMessage(entry), /private-marker/);
});
