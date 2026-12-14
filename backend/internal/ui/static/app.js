const configurationArchiveFiles = new Set(['manifest.json', 'routes.json', 'settings.json', 'certificate-policy.json']);
const visibleLogFields = [
  'status', 'duration', 'size', 'bytes_read', 'route_id', 'route_host', 'route_name', 'listener_name', 'listener_port',
  'listener_protocol', 'backend_pool_name', 'upstream_host', 'routeId', 'routingRuleId', 'listenerId', 'backendPoolId',
  'host', 'hostname', 'name', 'port', 'protocol', 'exposure', 'targets', 'revision', 'committed', 'import', 'enabled',
  'listeners', 'backendPools', 'routingRules', 'routes', 'certificateSubjects', 'deploymentMode', 'azureEnabled', 'tokenRotated'
];

function validConfigurationArchive(data) {
  const bytes = new Uint8Array(data);
  if (bytes.length < 22) return false;
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  if (view.getUint32(0, true) !== 0x04034b50) return false;

  let endOffset = -1;
  const earliestEndOffset = Math.max(0, bytes.length - 65557);
  for (let offset = bytes.length - 22; offset >= earliestEndOffset; offset -= 1) {
    if (view.getUint32(offset, true) !== 0x06054b50) continue;
    if (offset + 22 + view.getUint16(offset + 20, true) === bytes.length) {
      endOffset = offset;
      break;
    }
  }
  if (endOffset < 0 || view.getUint16(endOffset + 4, true) !== 0 || view.getUint16(endOffset + 6, true) !== 0) return false;

  const diskEntries = view.getUint16(endOffset + 8, true);
  const totalEntries = view.getUint16(endOffset + 10, true);
  const directorySize = view.getUint32(endOffset + 12, true);
  const directoryOffset = view.getUint32(endOffset + 16, true);
  if (diskEntries !== configurationArchiveFiles.size || totalEntries !== configurationArchiveFiles.size || directoryOffset + directorySize !== endOffset) return false;

  const names = new Set();
  let entryOffset = directoryOffset;
  for (let index = 0; index < totalEntries; index += 1) {
    if (entryOffset + 46 > endOffset || view.getUint32(entryOffset, true) !== 0x02014b50) return false;
    const nameLength = view.getUint16(entryOffset + 28, true);
    const extraLength = view.getUint16(entryOffset + 30, true);
    const commentLength = view.getUint16(entryOffset + 32, true);
    const nextOffset = entryOffset + 46 + nameLength + extraLength + commentLength;
    if (nextOffset > endOffset) return false;
    names.add(new TextDecoder().decode(bytes.subarray(entryOffset + 46, entryOffset + 46 + nameLength)));
    entryOffset = nextOffset;
  }
  return entryOffset === endOffset && names.size === configurationArchiveFiles.size && [...configurationArchiveFiles].every((name) => names.has(name));
}

function emptySession() {
  return {
    token: '',
    loginToken: '',
    loginError: '',
    activeView: 'dashboard',
    menuOpen: false,
    alert: '',
    notice: '',
    lastUpdated: null,
    isRefreshing: false,
    isActing: false,
    rotatingToken: false,
    detailLoading: false,
    certificateLoaded: false,
    discoveryLoaded: false,
    certificateDirty: false,
    securityDirty: false,
    systemDirty: false,
    settings: null,
    azurePermissionCheck: null,
    securityForm: emptySecurityForm(),
    systemForm: emptySystemForm(),
    routeSection: 'routingRules',
    editor: '',
    editorOpener: null,
    reviewMode: '',
    review: null,
    reviewError: '',
    reviewLoading: false,
    reviewSubmitting: false,
    discardRequested: false,
    reviewOpener: null,
    editingListenerId: '',
    editingBackendPoolId: '',
    editingRoutingRuleId: '',
    resourceToDelete: null,
    status: null,
    containers: [],
    discoveryWarning: '',
    bindForms: {},
    certificateForm: emptyCertificateForm(),
    certificateRuntime: emptyCertificateRuntime(),
    certificateFilter: 'all',
    certificateToArchive: null,
    logEntries: [],
    logsLoaded: false,
    logsLoading: false,
    logLevel: 'all',
    logSource: 'routing',
    logQuery: '',
    configurationFileName: '',
    configurationImportResult: null,
    listenerForm: emptyListenerForm(),
    backendPoolForm: emptyBackendPoolForm(),
    routingRuleForm: emptyRoutingRuleForm()
  };
}

document.addEventListener('alpine:init', () => {
  Alpine.data('gatewayApp', () => ({
    ...emptySession(),
    locale: localStorage.getItem('gatewayLocale') || defaultLocale,
    sessionEpoch: 0,
    detailRequest: 0,
    reviewRequest: 0,
    navItems: [
      { view: 'dashboard', label: 'nav.dashboard' },
      { view: 'routes', label: 'nav.routes' },
      { view: 'discovery', label: 'nav.discovery' },
      { view: 'platform', label: 'nav.platform' },
      { view: 'certificates', label: 'nav.certificates' },
      { view: 'security', label: 'nav.security' },
      { view: 'settings', label: 'nav.settings' },
      { view: 'logs', label: 'nav.logs' }
    ],

    init() {
      localStorage.removeItem('gatewayToken');
      if (!supportedLocales.includes(this.locale)) this.locale = 'en';
      this.applyLocale();
      this.$watch('locale', () => this.applyLocale());
      this.$nextTick(() => this.openLogin());
    },

    applyLocale() {
      localStorage.setItem('gatewayLocale', this.locale);
      document.documentElement.lang = this.locale;
      this.updateDocumentTitle();
    },

    async login() {
      const token = this.loginToken.trim();
      if (!token || this.isActing) return;
      const session = ++this.sessionEpoch;
      this.loginError = '';
      this.token = token;
      this.isActing = true;
      try {
        const status = await this.api('/api/status');
        this.checkSession(session);
        this.loginToken = '';
        this.closeLogin();
        await this.refreshAll({ status });
      } catch (error) {
        if (this.sessionEpoch !== session) return;
        if (error.status === 401) this.clearSession();
        else this.loginError = this.translateBackendText(error.message);
      } finally {
        if (this.sessionEpoch === session) this.isActing = false;
      }
    },

    signOut() {
      this.clearSession('');
    },

    clearSession(message = this.t('msg.invalidAdminToken')) {
      this.sessionEpoch++;
      for (const dialog of this.$root?.querySelectorAll('dialog[open]') || []) dialog.close();
      for (const details of this.$root?.querySelectorAll('details[open]') || []) details.open = false;
      if (this.$refs?.configurationImportInput) this.$refs.configurationImportInput.value = '';
      Object.assign(this, emptySession());
      localStorage.removeItem('gatewayToken');
      this.loginError = message;
      this.updateDocumentTitle();
      this.openLogin();
    },

    checkSession(session, token = this.token) {
      if (this.sessionEpoch !== session || this.token !== token) throw Object.assign(new Error(), { staleSession: true });
    },

    async refreshAll(options = {}) {
      if (this.isRefreshing || this.rotatingToken || !this.token) return;
      const session = this.sessionEpoch;
      const view = this.activeView;
      this.isRefreshing = true;
      try {
        this.clearMessages();
        const results = await Promise.allSettled([
          options.status || this.api('/api/status'),
          this.api('/api/settings')
        ]);
        if (session !== this.sessionEpoch) return;
        const [statusResult, settingsResult] = results;
        const errors = results.filter((result) => result.status === 'rejected' && !result.reason.staleSession).map((result) => result.reason);
        if (errors.some((error) => error.status === 401)) {
          this.clearSession();
          return;
        }
        if (statusResult.status === 'fulfilled') {
          this.status = statusResult.value;
          this.lastUpdated = new Date();
          if (!this.configurationImportPending()) this.configurationImportResult = null;
          if (!this.discoveryVisible() && this.activeView === 'discovery') {
            this.setActiveView('dashboard');
          }
        }
        if (settingsResult.status === 'fulfilled') {
          const force = Boolean(options.forceSettings);
          this.setSettingsForms(settingsResult.value, { security: force, system: force });
        }
        if (view === this.activeView && !options.summaryOnly) await this.loadViewDetails(view, options);
        if (session === this.sessionEpoch && errors.length) this.showAlert(errors.map((error) => this.translateBackendText(error.message)).join('; '));
      } finally {
        if (session === this.sessionEpoch) this.isRefreshing = false;
      }
    },

    async retryApplied() {
      await this.runAction(async (check) => {
        const result = await this.api('/api/reconcile/retry', { method: 'POST' });
        check();
        await this.refreshAll();
        check();
        if (result?.runtimeUnconfirmed) this.showAlert(this.t('dashboard.unconfirmed') + (result.error ? ' ' + this.translateBackendText(result.error) : ''));
        else if (result?.caddyLoaded && result.committed !== false && result.azure?.error) this.showAlert(this.t('dashboard.cloudIssue') + ' ' + this.translateBackendText(result.azure.error));
        else this.showReconcileOutcome(result, 'changes.retryDone', 'msg.reconcileFailed');
      });
    },

    routingChangesPending() {
      return Boolean(this.status?.routingChangesPending || this.configurationImportPending() || this.status?.routing?.changeCount > 0);
    },

    reviewButtonText() {
      return this.format('actions.review', { count: this.status?.routing?.changeCount ?? '—' });
    },

    canRollback() {
      return this.status?.routing?.previousRevision != null && !this.routingChangesPending();
    },

    async openReview(mode, opener) {
      if (this.busy() || this.reviewMode || !(mode === 'apply' ? this.routingChangesPending() : mode === 'rollback' && this.canRollback())) return;
      this.reviewOpener = opener || document.activeElement;
      this.reviewMode = mode;
      this.$refs.reviewDialog.showModal();
      await this.loadReview();
    },

    async loadReview() {
      if (!this.reviewMode || this.reviewSubmitting) return;
      const mode = this.reviewMode;
      const request = ++this.reviewRequest;
      const session = this.sessionEpoch;
      this.review = null;
      this.reviewError = '';
      this.discardRequested = false;
      this.reviewLoading = true;
      try {
        const review = await this.api('/api/changes?mode=' + mode);
        if (request !== this.reviewRequest || session !== this.sessionEpoch) return;
        if (review?.mode !== mode || !review.reviewId) throw new Error(this.t('changes.invalid'));
        if (mode === 'apply' && !review.importPending && review.desiredRevision === review.appliedRevision) throw new Error(this.t('changes.noDraft'));
        this.review = review;
      } catch (error) {
        if (session !== this.sessionEpoch || error.staleSession) return;
        if (error.status === 401) this.clearSession();
        else if (request === this.reviewRequest) this.reviewError = error.status === 409 ? this.t('changes.stale') : this.translateBackendText(error.message);
      } finally {
        if (session === this.sessionEpoch && request === this.reviewRequest) this.reviewLoading = false;
      }
    },

    closeReview() {
      if (this.reviewSubmitting) return;
      this.reviewRequest++;
      const opener = this.reviewOpener;
      this.$refs.reviewDialog.close();
      this.reviewMode = '';
      this.review = null;
      this.reviewOpener = null;
      this.reviewError = '';
      this.reviewLoading = false;
      this.discardRequested = false;
      this.restoreFocus(opener);
    },

    askDiscard() {
      if (!this.review || this.review.mode !== 'apply' || this.reviewSubmitting) return;
      this.discardRequested = true;
      this.$nextTick(() => this.$refs.confirmDiscard?.focus());
    },

    async confirmReview(discard = false) {
      const review = this.review;
      if (!review || this.reviewSubmitting || this.busy() || (discard && (review.mode !== 'apply' || !this.discardRequested))) return;
      const session = this.sessionEpoch;
      this.reviewSubmitting = true;
      await this.runAction(async () => {
        let result;
        try {
          result = await this.api('/api/changes/' + (discard ? 'discard' : 'apply'), {
            method: 'POST', body: JSON.stringify({ mode: review.mode, reviewId: review.reviewId })
          });
        } catch (error) {
          if (session !== this.sessionEpoch || error.staleSession) return;
          if (error.status === 401) { this.clearSession(); return; }
          this.review = null;
          this.discardRequested = false;
          this.reviewError = error.status === 409 ? this.t('changes.stale') : this.translateBackendText(error.message);
          await this.refreshAll({ summaryOnly: true });
          this.checkSession(session);
          this.$nextTick(() => { if (this.reviewMode && this.sessionEpoch === session) this.$refs.reloadPreview?.focus(); });
          return;
        }
        this.checkSession(session);
        const importResolved = review.importPending && (discard || result?.committed);
        if (importResolved) this.invalidateCertificateForm();
        await this.refreshAll({ forceSettings: importResolved, forceCertificate: importResolved });
        this.checkSession(session);
        this.reviewSubmitting = false;
        this.closeReview();
        if (discard) this.showNotice(this.t(review.importPending ? 'changes.importDiscarded' : 'changes.discarded'));
        else this.showPublicationOutcome(result);
      });
      if (session === this.sessionEpoch) this.reviewSubmitting = false;
    },

    networkImpact() {
      return ['dnsAdded', 'dnsRemoved', 'portsAdded', 'portsRemoved', 'subjectsAdded', 'subjectsRemoved']
        .filter((key) => this.review?.network?.[key]?.length)
        .map((key) => ({ label: this.t('changes.' + key), value: this.review.network[key].join(', ') }));
    },

    changeName(change) {
      if (change.kind === 'certificate') return this.t('sections.certificatePolicy');
      if (change.kind === 'settings') {
        const label = { security: 'sections.securityBaseline', protectedRoutes: 'changes.protectedRoutes', deploymentMode: 'forms.deploymentMode', azure: 'sections.azureSettings' }[change.id];
        if (typeof label === 'string') return this.t(label);
      }
      return change.name || change.id;
    },

    showPublicationOutcome(result) {
      const committed = result?.committed === true;
      const partial = committed && (result.azure?.error || result.error);
      const cloud = !committed ? 'changes.notRun' : partial ? 'changes.cloudFailed' :
        result.azure?.enabled ? 'changes.cloudDone' : 'status.disabled';
      const message = this.format('changes.result', {
        caddy: this.t(result?.runtimeUnconfirmed ? 'runtime.unconfirmed' : result?.caddyLoaded ? 'status.loaded' : 'msg.caddyNotLoaded'),
        local: this.t(committed ? 'changes.committed' : 'changes.notCommitted'),
        cloud: this.t(cloud)
      }) + (committed && this.settings?.restartRequired ? ' ' + this.t('status.restartRequired') : '');
      if (!committed || result.runtimeUnconfirmed || partial) {
        const error = result?.error || result?.azure?.error;
        this.showAlert(error ? message + ' ' + this.translateBackendText(error) : message);
      } else {
        this.showNotice(message);
      }
    },

    async saveListener() {
      const editingID = this.editingListenerId;
      const existing = editingID ? this.listeners().find((listener) => listener.id === editingID) : null;
      const listener = {
        ...(existing || {}),
        name: this.listenerForm.name,
        hostname: this.listenerForm.hostname,
        port: Number(this.listenerForm.port),
        protocol: this.listenerForm.protocol
      };
      await this.runAction(async (check) => {
        const result = await this.api(editingID ? '/api/listeners/' + encodeURIComponent(editingID) : '/api/listeners', {
          method: editingID ? 'PUT' : 'POST',
          body: JSON.stringify(listener)
        });
        check();
        const listenerID = result.listener.id;
        await this.refreshAll();
        check();
        this.closeEditor(true);
        if (!this.routingRuleForm.listenerId) this.routingRuleForm.listenerId = listenerID;
        this.showNotice(this.t('msg.routingChangeSaved'));
      });
    },

    beginEditListener(listener, opener) {
      this.editingListenerId = listener.id;
      this.listenerForm = {
        name: listener.name || '',
        hostname: listener.hostname || '',
        port: Number(listener.port) || 443,
        protocol: listener.protocol || 'https'
      };
      this.openEditor('listeners', opener);
    },

    resetListenerForm() {
      this.listenerForm = emptyListenerForm();
      this.editingListenerId = '';
    },

    onListenerProtocolChanged() {
      const port = Number(this.listenerForm.port);
      if (this.listenerForm.protocol === 'https' && port === 80) this.listenerForm.port = 443;
      if (this.listenerForm.protocol === 'http' && port === 443) this.listenerForm.port = 80;
    },

    async saveBackendPool() {
      const editingID = this.editingBackendPoolId;
      const existing = editingID ? this.backendPools().find((pool) => pool.id === editingID) : null;
      let targets = parseBackendTargets(this.backendPoolForm.targetsText);
      if (targets.length === 0) {
        this.showAlert(this.t('msg.noBackendTargets'));
        return;
      }
      const existingTargets = existing?.targets || [];
      targets = targets.map((target) => {
        const preserved = existingTargets.find((candidate) => candidate.address === target.address && Number(candidate.port || 0) === Number(target.port || 0));
        return { ...(preserved || {}), ...target };
      });
      const pool = { ...(existing || {}), name: this.backendPoolForm.name, targets };
      await this.runAction(async (check) => {
        const result = await this.api(editingID ? '/api/backend-pools/' + encodeURIComponent(editingID) : '/api/backend-pools', {
          method: editingID ? 'PUT' : 'POST',
          body: JSON.stringify(pool)
        });
        check();
        const backendPoolID = result.backendPool.id;
        await this.refreshAll();
        check();
        this.closeEditor(true);
        if (!this.routingRuleForm.backendPoolId) this.routingRuleForm.backendPoolId = backendPoolID;
        this.showNotice(this.t('msg.routingChangeSaved'));
      });
    },

    beginEditBackendPool(pool, opener) {
      this.editingBackendPoolId = pool.id;
      this.backendPoolForm = {
        name: pool.name || '',
        targetsText: (pool.targets || []).map((target) => formatBackendTarget(target)).join('\n')
      };
      this.openEditor('backendPools', opener);
    },

    resetBackendPoolForm() {
      this.backendPoolForm = emptyBackendPoolForm();
      this.editingBackendPoolId = '';
    },

    backendTargetLabel(target) {
      return formatBackendTarget(target);
    },

    async saveRoutingRule() {
      const editingID = this.editingRoutingRuleId;
      const existing = editingID ? this.routingRules().find((rule) => rule.id === editingID) : null;
      const rule = {
        ...(existing || {}),
        name: this.routingRuleForm.name,
        listenerId: this.routingRuleForm.listenerId,
        backendPoolId: this.routingRuleForm.backendPoolId,
        backendPort: Number(this.routingRuleForm.backendPort),
        backendProtocol: this.routingRuleForm.backendProtocol,
        headers: routingRuleHeaders(existing?.headers, this.routingRuleForm.backendHostHeader),
        pathPrefix: this.routingRuleForm.pathPrefix,
        healthPath: this.routingRuleForm.healthPath,
        exposure: this.routingRuleForm.exposure,
        enabled: Boolean(this.routingRuleForm.enabled)
      };
      await this.runAction(async (check) => {
        await this.api(editingID ? '/api/routing-rules/' + encodeURIComponent(editingID) : '/api/routing-rules', {
          method: editingID ? 'PUT' : 'POST',
          body: JSON.stringify(rule)
        });
        check();
        await this.refreshAll();
        check();
        this.closeEditor(true);
        this.showNotice(this.t('msg.routingChangeSaved'));
      });
    },

    beginEditRoutingRule(rule, opener) {
      this.editingRoutingRuleId = rule.id;
      this.routingRuleForm = {
        name: rule.name || '',
        listenerId: rule.listenerId || '',
        backendPoolId: rule.backendPoolId || '',
        backendPort: Number(rule.backendPort) || 80,
        backendProtocol: rule.backendProtocol || 'http',
        backendHostHeader: headerValue(rule.headers, 'Host'),
        pathPrefix: rule.pathPrefix || '',
        healthPath: rule.healthPath || '',
        exposure: rule.exposure || 'public',
        enabled: Boolean(rule.enabled)
      };
      this.openEditor('routingRules', opener);
    },

    resetRoutingRuleForm() {
      this.routingRuleForm = emptyRoutingRuleForm();
      this.editingRoutingRuleId = '';
    },

    canSaveRoutingRule() {
      return Boolean(this.routingRuleForm.listenerId && this.routingRuleForm.backendPoolId && Number(this.routingRuleForm.backendPort));
    },

    onBackendProtocolChanged() {
      const port = Number(this.routingRuleForm.backendPort);
      if (this.routingRuleForm.backendProtocol === 'https' && port === 80) this.routingRuleForm.backendPort = 443;
      if (this.routingRuleForm.backendProtocol === 'http' && port === 443) this.routingRuleForm.backendPort = 80;
    },

    requestDeleteResource(kind, resource) {
      this.resourceToDelete = { kind, resource };
      const dialog = this.$refs.deleteResourceDialog;
      if (dialog && !dialog.open) dialog.showModal();
    },

    cancelDeleteResource() {
      const dialog = this.$refs.deleteResourceDialog;
      if (dialog && dialog.open) dialog.close();
      this.resourceToDelete = null;
    },

    deleteResourceConfirmation() {
      const target = this.resourceToDelete;
      if (!target) return '';
      return this.format('msg.confirmDeleteResource', {
        type: this.t('resources.' + target.kind),
        name: target.resource.name || target.resource.hostname || target.resource.id
      });
    },

    async confirmDeleteResource() {
      const target = this.resourceToDelete;
      this.cancelDeleteResource();
      if (!target) return;
      const settings = {
        listener: { endpoint: '/api/listeners/', editingID: this.editingListenerId, reset: () => this.resetListenerForm() },
        backendPool: { endpoint: '/api/backend-pools/', editingID: this.editingBackendPoolId, reset: () => this.resetBackendPoolForm() },
        routingRule: { endpoint: '/api/routing-rules/', editingID: this.editingRoutingRuleId, reset: () => this.resetRoutingRuleForm() }
      }[target.kind];
      if (!settings) return;
      await this.runAction(async (check) => {
        await this.api(settings.endpoint + encodeURIComponent(target.resource.id), { method: 'DELETE' });
        check();
        if (settings.editingID === target.resource.id) settings.reset();
        await this.refreshAll();
        check();
        this.showNotice(this.t('msg.routingChangeSaved'));
      });
    },

    openEditor(section, opener) {
      this.clearMessages();
      this.editor = section;
      this.editorOpener = opener || this.$refs[section + 'Add'];
      this.$nextTick(() => {
        if (this.editor === section) this.$refs[section + 'Editor'].showModal();
      });
    },

    closeEditor(saved = false) {
      const section = this.editor;
      if (!section || (this.isActing && !saved)) return;
      const opener = this.editorOpener;
      this.$refs[section + 'Editor'].close();
      if (section === 'listeners') this.resetListenerForm();
      if (section === 'backendPools') this.resetBackendPoolForm();
      if (section === 'routingRules') this.resetRoutingRuleForm();
      this.editor = '';
      this.editorOpener = null;
      this.restoreFocus(opener, this.$refs[section + 'Add']);
    },

    restoreFocus(opener, fallback) {
      const session = this.sessionEpoch;
      this.$nextTick(() => {
        if (session !== this.sessionEpoch) return;
        const target = [opener, fallback, this.$refs.pageHeading].find((item) => item?.isConnected && !item.disabled && item.getClientRects().length);
        target?.focus();
      });
    },

    async bindContainer(container) {
      if (!this.canBindContainer(container)) {
		this.showAlert(this.bindHint(container));
		return;
	  }
      const form = this.bindForms[container.id];
      const payload = {
        containerId: container.id,
        host: form.host,
        port: Number(form.port),
        scheme: form.scheme,
        exposure: form.exposure,
        https: form.https
      };
      await this.runAction(async (check) => {
        await this.api('/api/discovery/bind', { method: 'POST', body: JSON.stringify(payload) });
        check();
        await this.refreshAll();
        check();
        this.showNotice(this.t('msg.routingChangeSaved'));
      });
    },

    async saveCertificate(successKey = 'msg.certificateSaved') {
      if (this.certificateForm.issuer === 'custom' && !this.certificateForm.caDirectory) {
        this.showAlert(this.t('msg.customCARequired'));
        return false;
      }
      const subjects = this.certificateForm.subjectsText.split(/[\s,]+/).filter(Boolean);
      if (subjects.some((subject) => subject.startsWith('*.')) && !this.certificateForm.dnsProvider) {
        this.showAlert(this.t('msg.wildcardRequiresDNS'));
        return false;
      }
      const payload = {
        issuer: this.certificateForm.issuer,
        email: this.certificateForm.email,
        staging: this.certificateForm.staging,
        caDirectory: this.certificateForm.caDirectory,
        subjects,
        renewalWindowRatio: Number(this.certificateForm.renewalWindowRatio),
        dnsChallenge: {
          provider: this.certificateForm.dnsProvider,
          azure: {
            subscriptionId: this.certificateForm.azureSubscriptionId,
            resourceGroup: this.certificateForm.azureResourceGroup,
            authentication: this.certificateForm.azureAuthentication,
            tenantId: this.certificateForm.azureTenantId,
            clientId: this.certificateForm.azureClientId,
            clientSecret: this.certificateForm.azureClientSecret
          }
        }
      };
      return this.runAction(async (check) => {
        const result = await this.api('/api/certificate', { method: 'PUT', body: JSON.stringify(payload) });
        check();
        this.setCertificateForm(result.certificate);
        await this.refreshAll({ summaryOnly: true });
        check();
        this.showReconcileOutcome(result.reconcile, successKey, 'msg.certificateSaveFailed');
      });
    },

    async refreshCertificateStatus() {
      await this.loadViewDetails('certificates', { showMessage: true });
    },

    async enableEarlyRenewal() {
      if (this.certificateDirty) {
        this.showAlert(this.t('msg.unsavedCertificate'));
        return;
      }
      const previousRatio = this.certificateForm.renewalWindowRatio;
      const session = this.sessionEpoch;
      this.certificateForm.renewalWindowRatio = 0.5;
      const saved = await this.saveCertificate('msg.earlyRenewalEnabled');
      if (!saved && this.sessionEpoch === session) this.certificateForm.renewalWindowRatio = previousRatio;
    },

    async refreshCertificate() {
      if (this.certificateDirty) {
        this.showAlert(this.t('msg.unsavedCertificate'));
        return;
      }
      await this.runAction(async (check) => {
        const result = await this.api('/api/certificate/refresh', { method: 'POST' });
        check();
        this.setCertificateForm(result.certificate);
        await this.refreshAll({ summaryOnly: true });
        check();
        this.showReconcileOutcome(result.reconcile, 'msg.certificateRefreshed', 'msg.certificateRefreshFailed');
      });
    },

    async saveSecuritySettings() {
      const maxRequestBodyBytes = mebibytesToBytes(this.securityForm.maxRequestBodyMiB);
      if (maxRequestBodyBytes === null) {
        this.showAlert(this.t('msg.invalidMaxRequestBody'));
        return;
      }
      const payload = {
        security: {
          enabled: Boolean(this.securityForm.enabled),
          maxRequestBodyBytes,
          deniedMethods: parseList(this.securityForm.deniedMethodsText).map((value) => value.toUpperCase()),
          deniedPathPrefixes: parseList(this.securityForm.deniedPathsText),
          allowedCidrs: parseList(this.securityForm.allowedCidrsText),
          blockedCidrs: parseList(this.securityForm.blockedCidrsText)
        },
        internalSourceRanges: parseList(this.securityForm.internalSourceRangesText),
        protectedRoutes: {
          allowBearerToken: Boolean(this.securityForm.allowBearerToken),
          allowAdminTokenHeader: Boolean(this.securityForm.allowAdminTokenHeader)
        }
      };
      await this.runAction(async (check) => {
        const result = await this.api('/api/settings/security', { method: 'PUT', body: JSON.stringify(payload) });
        check();
        this.setSettingsForms(result.settings, { security: true });
        await this.refreshAll();
        check();
        this.showReconcileOutcome(result.reconcile, 'msg.securitySaved', 'msg.securitySaveFailed');
      });
    },

    azureFormPayload() {
      return {
        enabled: Boolean(this.systemForm.azureEnabled),
        manageDNS: Boolean(this.systemForm.azureManageDNS),
        manageNSG: Boolean(this.systemForm.azureManageNSG),
        subscriptionId: this.systemForm.azureSubscriptionId,
        resourceGroup: this.systemForm.azureResourceGroup,
        dnsZoneName: '',
        dnsZones: parseAzureDNSZones(this.systemForm.azureDNSZonesText, this.systemForm.azureResourceGroup),
        networkSecurityGroupResourceGroup: this.systemForm.azureNSGResourceGroup,
        networkSecurityGroupName: this.systemForm.azureNSGName,
        publicIpAddress: this.systemForm.azurePublicIP,
        nsgPriority: Number(this.systemForm.azureNSGPriority) || 120,
        nsgSourceAddressPrefixes: parseList(this.systemForm.azureNSGSourcesText)
      };
    },

    async checkAzurePermissions() {
      this.azurePermissionCheck = null;
      await this.runAction(async (check) => {
        const result = await this.api('/api/settings/azure/permissions', {
          method: 'POST',
          body: JSON.stringify({ azure: this.azureFormPayload() })
        });
        check();
        this.azurePermissionCheck = result;
      });
    },

    async saveSystemSettings() {
      if (this.busy() || !this.token) return;
      const newToken = this.systemForm.adminToken.trim();
      if (newToken && !validAdminToken(newToken)) {
        this.showAlert(this.t('msg.invalidAdminTokenFormat'));
        return;
      }
      const payload = {
        deploymentMode: this.systemForm.deploymentMode,
        adminToken: newToken,
        azure: this.azureFormPayload()
      };
      // Requests from before rotation must not expire the replacement login.
      if (newToken) { this.sessionEpoch++; this.rotatingToken = true; }
      const session = this.sessionEpoch;
      await this.runAction(async (check) => {
        const result = await this.api('/api/settings/system', { method: 'PUT', body: JSON.stringify(payload) });
        check();
        if (newToken) {
          this.token = newToken;
          this.rotatingToken = false;
        }
        this.setSettingsForms(result.settings, { system: true });
        await this.refreshAll();
        check();
        const reconcileError = result.reconcile ? this.reconcileError(result.reconcile) : '';
        if (reconcileError) {
          const issue = result.reconcile.caddyLoaded ? this.format('changes.immediatePartial', { error: reconcileError }) : reconcileError;
          this.showAlert(issue + (result.settings?.restartRequired ? ' ' + this.t('status.restartRequired') : ''));
        } else {
          this.showNotice(this.t(result.settings?.restartRequired ? 'msg.settingsSavedRestart' : 'msg.settingsSaved'));
        }
      });
      if (session === this.sessionEpoch) this.rotatingToken = false;
    },

    configurationImportPending() {
      return Boolean(this.status?.configurationImportPending);
    },

    selectConfigurationArchive(event) {
      this.configurationFileName = event.target.files?.[0]?.name || '';
      this.configurationImportResult = null;
    },

    async exportConfiguration() {
      await this.runAction(async (check) => {
        const { data, disposition } = await this.api('/api/settings/configuration', {}, async (response) => ({
          data: await response.arrayBuffer(), disposition: response.headers.get('Content-Disposition') || ''
        }));
        check();
        if (!validConfigurationArchive(data)) throw new Error(this.t('msg.configurationExportInvalid'));
        const filenameMatch = disposition.match(/filename="?([^";]+)"?/i);
        const fallbackDate = new Date().toISOString().slice(0, 10).replaceAll('-', '');
        const download = document.createElement('a');
        const blob = new Blob([data], { type: 'application/zip' });
        const objectURL = URL.createObjectURL(blob);
        download.href = objectURL;
        download.download = filenameMatch?.[1] || `caddyproxy_config_${fallbackDate}.zip`;
        document.body.appendChild(download);
        download.click();
        download.remove();
        setTimeout(() => URL.revokeObjectURL(objectURL), 60000);
        this.showNotice(this.t('msg.configurationExported'));
      });
    },

    async importConfiguration() {
      const archive = this.$refs.configurationImportInput?.files?.[0];
      if (!archive) {
        this.showAlert(this.t('msg.selectConfigurationArchive'));
        return;
      }
      await this.runAction(async (check) => {
        const result = await this.api('/api/settings/configuration', {
          method: 'POST',
          headers: { 'Content-Type': 'application/zip' },
          body: archive
        });
        check();
        this.configurationImportResult = result;
        this.configurationFileName = '';
        this.$refs.configurationImportInput.value = '';
        this.invalidateCertificateForm();
        await this.refreshAll({ forceSettings: true });
        check();
        this.showNotice(this.format('msg.configurationImported', {
          listeners: result.listeners,
          pools: result.backendPools,
          rules: result.routingRules,
          subjects: result.certificateSubjects
        }));
      });
    },

    setSettingsForms(settings, force = {}) {
      const source = settings || {};
      this.settings = source;
      if (!this.securityDirty || force.security) this.setSecurityForm(source);
      if (!this.systemDirty || force.system) this.setSystemForm(source);
    },

    setSecurityForm(source) {
      const security = source.security || {};
      const protectedRoutes = source.protectedRoutes || {};
      this.securityForm = {
        enabled: Boolean(security.enabled),
        maxRequestBodyMiB: bytesToMebibytes(security.maxRequestBodyBytes),
        deniedMethodsText: (security.deniedMethods || []).join('\n'),
        deniedPathsText: (security.deniedPathPrefixes || []).join('\n'),
        allowedCidrsText: (security.allowedCidrs || []).join('\n'),
        blockedCidrsText: (security.blockedCidrs || []).join('\n'),
        internalSourceRangesText: (source.internalSourceRanges || []).join('\n'),
        allowBearerToken: Boolean(protectedRoutes.allowBearerToken),
        allowAdminTokenHeader: Boolean(protectedRoutes.allowAdminTokenHeader)
      };
      this.securityDirty = false;
    },

    setSystemForm(source) {
      const azure = source.azure || {};
      this.azurePermissionCheck = null;
      this.systemForm = {
        deploymentMode: source.deploymentMode || this.status?.deploymentMode || 'container-socket',
        adminToken: '',
        azureEnabled: Boolean(azure.enabled),
        azureManageDNS: Boolean(azure.manageDNS),
        azureManageNSG: Boolean(azure.manageNSG),
        azureSubscriptionId: azure.subscriptionId || '',
        azureResourceGroup: azure.resourceGroup || '',
        azureDNSZonesText: formatAzureDNSZones(azure.dnsZones || [], azure.dnsZoneName, azure.resourceGroup),
        azureNSGResourceGroup: azure.networkSecurityGroupResourceGroup || azure.resourceGroup || '',
        azureNSGName: azure.networkSecurityGroupName || '',
        azurePublicIP: azure.publicIpAddress || '',
        azureNSGPriority: Number(azure.nsgPriority) || 120,
        azureNSGSourcesText: (azure.nsgSourceAddressPrefixes || ['*']).join('\n')
      };
      this.systemDirty = false;
    },

    markSecurityDirty() {
      this.securityDirty = true;
    },

    markSystemDirty() {
      this.systemDirty = true;
    },

    discardSecurityChanges() {
      this.clearMessages();
      if (this.settings) this.setSecurityForm(this.settings);
      else this.securityForm = emptySecurityForm();
      this.securityDirty = false;
    },

    discardSystemChanges() {
      this.clearMessages();
      if (this.settings) this.setSystemForm(this.settings);
      else this.systemForm = emptySystemForm();
      this.systemDirty = false;
    },

    activeDeploymentText() {
      const mode = this.settings?.activeDeploymentMode || this.status?.deploymentMode;
      const label = mode === 'azure-vm' ? this.t('deployment.azureVM') : this.t('deployment.containerSocket');
      return this.format('status.activeDeployment', { deployment: label });
    },

    azurePermissionGroups() {
      const result = this.azurePermissionCheck || {};
      return [
        { key: 'dns', label: this.t('settings.azureDnsPermissions'), configured: Boolean(result.dns?.configured), targets: result.dns?.targets || [] },
        { key: 'network', label: this.t('settings.azureNetworkPermissions'), configured: Boolean(result.network?.configured), targets: result.network?.targets || [] }
      ];
    },

    permissionGroupState(group) {
      if (!group.configured) return { text: this.t('status.notConfigured'), className: '' };
      if (!group.targets.length || group.targets.some((target) => target.error)) {
        return { text: this.t('status.unableToVerify'), className: 'error' };
      }
      if (group.targets.every((target) => target.granted)) {
        return { text: this.t('status.granted'), className: 'ok' };
      }
      return { text: this.t('status.missingPermissions'), className: 'warn' };
    },

    permissionTargetState(target) {
      if (target.granted) return { text: this.t('status.granted'), className: 'ok' };
      if (target.error) return { text: this.t('status.unableToVerify'), className: 'error' };
      return { text: this.t('status.missingPermissions'), className: 'warn' };
    },

    async runAction(action) {
      if (this.isActing || !this.token) return false;
      const session = this.sessionEpoch;
      this.isActing = true;
      try {
        this.clearMessages();
        await action(() => this.checkSession(session));
        return session === this.sessionEpoch;
      } catch (error) {
        if (session === this.sessionEpoch) this.handleActionError(error);
        return false;
      } finally {
        if (session === this.sessionEpoch) this.isActing = false;
      }
    },

    handleActionError(error) {
      if (error.staleSession) return;
      if (error.status === 401) this.clearSession();
      else this.showAlert(error.message);
    },

    async api(path, options = {}, read) {
      const session = this.sessionEpoch, token = this.token;
      try {
        const response = await fetch(path, {
          ...options, cache: 'no-store',
          headers: { 'Content-Type': 'application/json', 'Authorization': 'Bearer ' + token, ...(options.headers || {}) }
        });
        this.checkSession(session, token);
        if (response.status === 401) this.clearSession();
        this.checkSession(session, token);
        if (!response.ok) throw await this.responseError(response);
        const payload = read ? await read(response) : await response.text();
        this.checkSession(session, token);
        if (read || !payload) return payload || null;
        try { return JSON.parse(payload); }
        catch { throw new Error('Invalid JSON response'); }
      } catch (error) {
        this.checkSession(session, token);
        throw error;
      }
    },

    async responseError(response) {
      const text = await response.text();
      let message = response.statusText;
      if (text) {
        try {
          message = JSON.parse(text)?.error || message;
        } catch {
          // A proxy error page is not a trusted diagnostic.
        }
      }
      const error = new Error(message);
      error.status = response.status;
      return error;
    },

    showReconcileOutcome(result, successKey, failureKey) {
      const error = this.reconcileError(result);
      if (error && result?.caddyLoaded && (result.azure?.error || result.error) && !result.runtimeUnconfirmed && result.committed !== false) {
        this.showAlert(this.format('changes.immediatePartial', { error }));
      } else if (error) {
        this.showAlert(this.format(failureKey, { error }));
      } else {
        this.showNotice(this.t(successKey));
      }
    },

    reconcileError(result) {
      if (result?.runtimeUnconfirmed) return this.t('runtime.unconfirmed');
      if (result?.error || result?.azure?.error) return this.translateBackendText(result.error || result.azure.error);
      if (!result?.caddyLoaded) return this.t('msg.caddyNotLoaded');
      return '';
    },

    invalidateCertificateForm() {
      this.certificateLoaded = false;
      this.certificateDirty = false;
      this.certificateForm = emptyCertificateForm();
      this.certificateRuntime = emptyCertificateRuntime();
    },

    setCertificateForm(certificate) {
      const source = certificate || {};
      const dns = source.dnsChallenge || {};
      const azure = dns.azure || {};
      this.certificateForm = {
        ...emptyCertificateForm(),
        issuer: source.issuer || 'letsencrypt',
        email: source.email || '',
        staging: Boolean(source.staging),
        caDirectory: source.caDirectory || '',
        subjectsText: (source.subjects || []).join('\n'),
        renewalWindowRatio: Number(source.renewalWindowRatio) || (1 / 3),
        dnsProvider: dns.provider || '',
        azureSubscriptionId: azure.subscriptionId || '',
        azureResourceGroup: azure.resourceGroup || '',
        azureAuthentication: azure.authentication || 'managedidentity',
        azureTenantId: azure.tenantId || '',
        azureClientId: azure.clientId || '',
        azureClientSecret: '',
        clientSecretConfigured: Boolean(azure.clientSecretConfigured),
        runtimeOnly: Boolean(source.runtimeOnly),
        persisted: Boolean(source.persisted)
      };
      this.setCertificateRuntime(source.runtime);
      this.certificateLoaded = true;
      this.certificateDirty = false;
    },

    setCertificateRuntime(runtime) {
      const source = runtime || {};
      this.certificateRuntime = {
        available: Boolean(source.available),
        storageDirectory: source.storageDirectory || '',
        scannedAt: source.scannedAt || '',
        certificates: Array.isArray(source.certificates) ? source.certificates : [],
        warnings: Array.isArray(source.warnings) ? source.warnings : [],
        error: source.error || '',
        policyKnown: Boolean(source.policyKnown),
        policyError: source.policyError || '',
        managedSubjects: Array.isArray(source.managedSubjects) ? source.managedSubjects : [],
        events: Array.isArray(source.events) ? source.events : []
      };
    },

    filteredCertificates() {
      const priority = (certificate) => certificate.usage !== 'managed' ? 2 : certificate.state === 'valid' ? 1 : 0;
      return this.certificateRuntime.certificates.filter((certificate) => {
        if (this.certificateFilter === 'all') return true;
        if (this.certificateFilter === 'history') return ['covered', 'unreferenced'].includes(certificate.usage);
        return (certificate.usage || 'unknown') === this.certificateFilter;
      }).sort((left, right) => priority(left) - priority(right));
    },

    certificateUsage(certificate) {
      const usage = ['managed', 'covered', 'unreferenced'].includes(certificate?.usage) ? certificate.usage : 'unknown';
      return { text: this.t('certificates.' + usage), className: usage === 'managed' ? 'ok' : '' };
    },

    certificateSummaryState(certificate) {
      return certificate.usage === 'managed' ? this.certificateState(certificate) : this.certificateUsage(certificate);
    },

    canArchiveCertificate(certificate) {
      return Boolean(certificate?.canArchive && this.certificateRuntime.policyKnown && !this.certificateDirty && !this.configurationImportPending());
    },

    requestArchiveCertificate(certificate) {
      if (!this.canArchiveCertificate(certificate) || this.busy()) return;
      this.certificateToArchive = certificate;
      this.$refs.archiveCertificateDialog.showModal();
    },

    cancelArchiveCertificate() {
      this.$refs.archiveCertificateDialog.close();
      this.certificateToArchive = null;
    },

    async confirmArchiveCertificate() {
      const certificate = this.certificateToArchive;
      this.cancelArchiveCertificate();
      if (!this.canArchiveCertificate(certificate)) return;
      await this.runAction(async (check) => {
        const result = await this.api('/api/certificate/archive', {
          method: 'POST',
          body: JSON.stringify({ id: certificate.id, fingerprintSha256: certificate.fingerprintSha256, confirm: true })
        });
        check();
        const refreshed = await this.api('/api/certificate');
        check();
        this.setCertificateRuntime(refreshed.runtime);
        this.showNotice(this.format('certificates.archived', { directory: result.directory }));
      });
    },

    markCertificateDirty() {
      this.certificateDirty = true;
    },

    normalizeCertificateIssuerForm() {
      if (this.certificateForm.issuer !== 'custom') this.certificateForm.caDirectory = '';
      if (this.certificateForm.issuer !== 'letsencrypt') this.certificateForm.staging = false;
      if (this.certificateForm.issuer === 'zerossl') this.certificateForm.dnsProvider = '';
    },

    ensureBindForm(container) {
      if (this.bindForms[container.id]) return;
      const ports = this.tcpPorts(container);
      const host = this.defaultHost(container);
      const labeledPort = Number(container.labels?.['caddy.port']) || 0;
      const port = ports.some((candidate) => candidate.privatePort === labeledPort) ? labeledPort : ports.length === 1 ? ports[0].privatePort : 0;
      this.bindForms[container.id] = {
        host,
        port,
        scheme: port === 443 ? 'https' : 'http',
        exposure: container.labels?.['exposure.mode'] || 'public',
        https: !host.endsWith('.localhost')
      };
    },

    bindPolicy(container) {
      return container.bindPolicy || { canBind: true, mode: 'unknown', gatewayNetworks: [] };
    },

    bindPolicyPort(container) {
      const policy = this.bindPolicy(container);
      return Number(policy.port) || Number(this.tcpPorts(container)[0]?.privatePort) || 0;
    },

    bindPolicyMatchesSelectedPort(container) {
      const selected = Number(this.bindForms[container.id]?.port) || 0;
      return selected > 0 && selected === this.bindPolicyPort(container);
    },

    canBindContainer(container) {
      return this.bindPolicy(container).canBind !== false && Number(this.bindForms[container.id]?.port) > 0;
    },

    canUseSuggestedRoute(container) {
      return Boolean(this.bindPolicy(container).suggestedUpstream) && this.bindPolicyMatchesSelectedPort(container);
    },

    onBindPortChanged(container) {
      const form = this.bindForms[container.id];
      if (form) form.scheme = Number(form.port) === 443 ? 'https' : 'http';
    },

    bindHint(container) {
      if (!Number(this.bindForms[container.id]?.port)) return this.t('msg.selectContainerPort');
      const policy = this.bindPolicy(container);
      const gatewayNetworks = this.listText(policy.gatewayNetworks || []);
      const loopback = 'http://127.0.0.1:' + this.bindForms[container.id].port;
      if (policy.suggestedUpstream && !this.bindPolicyMatchesSelectedPort(container)) {
        return this.format('msg.bindPolicyOtherPort', { port: this.bindPolicyPort(container), networks: gatewayNetworks || '-' });
      }
      switch (policy.mode) {
        case 'host-network':
          return this.format('msg.bindHostNetwork', { upstream: policy.suggestedUpstream, loopback });
        case 'published-port':
          return this.format('msg.bindPublishedPort', { upstream: policy.suggestedUpstream, networks: gatewayNetworks || '-' });
        case 'bridge-unreachable':
          return this.format('msg.bindBridgeUnreachable', { networks: gatewayNetworks || '-' });
        case 'network-unreachable':
          return this.format('msg.bindNetworkUnreachable', { networks: gatewayNetworks || '-' });
        case 'unknown':
          return policy.gatewayNetworks?.length ? '' : this.t('msg.bindUnknownGatewayNetwork');
        default:
          return '';
      }
    },

    useSuggestedRoute(container) {
      const policy = this.bindPolicy(container);
      if (!policy.suggestedUpstream || !this.bindPolicyMatchesSelectedPort(container)) return;
      const form = this.bindForms[container.id];
      let upstream;
      try {
        upstream = new URL(policy.suggestedUpstream.replace(/^https?:/, form.scheme + ':'));
      } catch {
        this.showAlert(this.t('msg.invalidUpstreamScheme'));
        return;
      }
      const backendProtocol = upstream.protocol.replace(':', '');
      const backendPort = Number(upstream.port) || (backendProtocol === 'https' ? 443 : 80);
      this.resetListenerForm();
      this.resetBackendPoolForm();
      this.resetRoutingRuleForm();
      this.listenerForm = {
        name: form.host,
        hostname: form.host,
        protocol: form.https ? 'https' : 'http',
        port: form.https ? 443 : 80
      };
      this.backendPoolForm = {
        name: container.name || form.host,
        targetsText: upstream.hostname.replace(/^\[|\]$/g, '')
      };
      this.routingRuleForm = {
        ...emptyRoutingRuleForm(),
        name: container.name || form.host,
        backendPort,
        backendProtocol,
        exposure: form.exposure
      };
      this.routeSection = 'listeners';
      this.setActiveView('routes');
      this.openEditor('listeners');
      this.showNotice(this.t('msg.routePrefilled'));
    },

    setRouteSection(section) {
      this.clearMessages();
      this.routeSection = section;
    },

    routeTabKey(event) {
      const sections = ['listeners', 'backendPools', 'routingRules'];
      const index = sections.indexOf(this.routeSection);
      const next = { ArrowLeft: (index + 2) % 3, ArrowRight: (index + 1) % 3, Home: 0, End: 2 }[event.key];
      if (!Number.isInteger(next)) return;
      event.preventDefault();
      this.setRouteSection(sections[next]);
      this.$root.querySelector('#' + this.routeSection + '-tab').focus();
    },

    setActiveView(view) {
      if (this.rotatingToken) return;
      this.clearMessages();
      this.menuOpen = false;
      this.detailRequest++;
      this.detailLoading = false;
      this.logsLoading = false;
      this.activeView = view;
      this.updateDocumentTitle();
      const loading = view === 'dashboard' ? this.refreshAll({ summaryOnly: true }) : this.loadViewDetails(view);
      this.$nextTick(() => {
        if (this.activeView !== view || this.editor || !this.token) return;
        window.scrollTo({ top: 0, left: 0, behavior: 'auto' });
        this.$refs.pageHeading.focus({ preventScroll: true });
      });
      return loading;
    },

    closeMenu(restore = false) {
      if (!this.menuOpen) return;
      this.menuOpen = false;
      if (restore) this.$refs.menuToggle.focus();
    },

    viewTitle() {
      const item = this.navItems.find((candidate) => candidate.view === this.activeView);
      return item ? this.t(item.label) : this.t('title');
    },

    visibleNavItems() {
      return this.navItems.filter((item) => item.view !== 'discovery' || this.discoveryVisible());
    },

    discoveryVisible() {
      return this.status?.deploymentMode !== 'azure-vm' || this.status?.docker?.enabled !== false;
    },

    deploymentLabel() {
      switch (this.status?.deploymentMode) {
        case 'container-socket':
          return this.t('deployment.containerSocket');
        case 'azure-vm':
          return this.t('deployment.azureVM');
        default:
          return this.status?.profile || '-';
      }
    },

    listenerPortHint() {
      return this.t(this.status?.deploymentMode === 'azure-vm' ? 'forms.listenerPortAzureHint' : 'forms.listenerPortContainerHint');
    },

    healthPathHint() {
      return this.format('forms.healthPathHint', { path: this.status?.health?.defaultPath || '/' });
    },

    exposureHint() {
      return this.t('exposureHint.' + (this.routingRuleForm.exposure || 'public'));
    },

    viewDescription() {
      return this.t('views.' + this.activeView + 'Description');
    },

    updateDocumentTitle() {
      document.title = this.viewTitle() + ' · ' + this.t('title');
    },

    subtitle() {
      if (!this.status) return this.t('app.loading');
      const updated = this.lastUpdated || new Date();
      return this.format('app.subtitle', { deployment: this.deploymentLabel(), time: updated.toLocaleString(this.locale) });
    },

    routes() {
      return this.status?.routes || [];
    },

    listeners() {
      return this.status?.listeners || [];
    },

    backendPools() {
      return this.status?.backendPools || [];
    },

    routingRules() {
      return this.status?.routingRules || [];
    },

    async refreshCurrentView() {
      await this.refreshAll();
    },

    async refreshLogs(showMessage = true) {
      if (this.logsLoading) return;
      await this.loadViewDetails('logs', { showMessage });
    },

    async loadViewDetails(view, options = {}) {
      if (!this.token || this.rotatingToken || !['certificates', 'discovery', 'logs'].includes(view)) return;
      const session = this.sessionEpoch;
      const request = ++this.detailRequest;
      const current = () => session === this.sessionEpoch && request === this.detailRequest;
      this.detailLoading = true;
      this.logsLoading = view === 'logs';
      try {
        if (options.showMessage) this.clearMessages();
        if (view === 'discovery') {
          const discovery = await this.api('/api/discovery/containers');
          if (!current()) return;
          this.discoveryWarning = discovery.warning || '';
          this.containers = discovery.containers || [];
          this.containers.forEach((container) => this.ensureBindForm(container));
          this.discoveryLoaded = true;
        } else if (view === 'certificates') {
          const certificate = await this.api('/api/certificate');
          if (!current()) return;
          if (this.certificateDirty && !options.forceCertificate) this.setCertificateRuntime(certificate.runtime);
          else this.setCertificateForm(certificate);
          if (options.showMessage) this.showNotice(this.t('msg.certificateStatusRefreshed'));
        } else {
          const [runtime, audit] = await Promise.all([this.api('/api/logs?limit=500'), this.api('/api/audit?limit=200')]);
          if (!current()) return;
          const auditEntries = (audit?.events || []).map((event) => ({
            time: event.time, source: 'audit', level: 'info', message: event.event, fields: event.fields || {}
          }));
          this.logEntries = [...(runtime?.entries || []), ...auditEntries].sort((left, right) => new Date(right.time) - new Date(left.time));
          this.logsLoaded = true;
          if (options.showMessage) this.showNotice(this.t('msg.logsRefreshed'));
        }
      } catch (error) {
        if (current() || (session === this.sessionEpoch && error.status === 401)) this.handleActionError(error);
      } finally {
        if (current()) {
          this.logsLoading = false;
          this.detailLoading = false;
        }
      }
    },

    logSources() {
      return [...new Set(this.logEntries.map((entry) => entry.source).filter(Boolean))].sort();
    },

    isAccessLog(entry) {
      return String(entry.source || '').includes('http.log.access');
    },

    isRoutingLog(entry) {
      const source = String(entry.source || '');
      if (this.isAccessLog(entry)) return true;
      if (source === 'gateway/reconcile') return ['error', 'warn', 'warning'].includes(String(entry.level || '').toLowerCase());
      if (source !== 'audit') return false;
      return /^(route\.|routing\.|listener\.|backend-pool\.|routing-rule\.|reconcile\.|configuration\.import\.)/.test(String(entry.message || ''));
    },

    filteredLogEntries() {
      const query = this.logQuery.trim().toLowerCase();
      return this.logEntries.filter((entry) => {
        const levelMatches = this.logLevel === 'all' || String(entry.level || 'info').toLowerCase() === this.logLevel;
        const sourceMatches = this.logSource === 'all' || (this.logSource === 'routing' ? this.isRoutingLog(entry) : entry.source === this.logSource);
        if (!levelMatches || !sourceMatches) return false;
        if (!query) return true;
        return `${this.logMessage(entry)} ${entry.source || ''} ${this.logFields(entry.fields)}`.toLowerCase().includes(query);
      });
    },

    logMessage(entry) {
      if (!this.isAccessLog(entry)) return entry.message || '-';
      const fields = entry.fields || {};
      const request = fields.request || {};
      const client = request.client_ip || request.remote_ip || '-';
      const method = request.method || '-';
      const target = `${request.host || fields.route_host || ''}${String(request.uri || '').split(/[?#]/, 1)[0]}` || '-';
      const protocol = String(fields.listener_protocol || '').toUpperCase();
      const endpoint = `${protocol || '?'}:${fields.listener_port || '?'}`;
      const listener = fields.listener_name ? `${fields.listener_name} (${endpoint})` : endpoint;
      const route = fields.route_name ? `${fields.route_name} (${fields.route_id || '-'})` : fields.route_id || fields.route_host || '-';
      const backend = fields.backend_pool_name && fields.upstream_host
        ? `${fields.backend_pool_name} (${fields.upstream_host})`
        : fields.upstream_host || fields.backend_pool_name || '-';
      const status = fields.status ?? '-';
      const duration = Number(fields.duration);
      const durationText = Number.isFinite(duration) ? `${duration * 1000 < 10 ? (duration * 1000).toFixed(1) : (duration * 1000).toFixed(0)} ms` : '-';
      return `${client} · ${method} ${target} → ${listener} → ${route} → ${backend} · ${status} · ${durationText}`;
    },

    logLevelClass(level) {
      const value = String(level || 'info').toLowerCase();
      return value === 'error' ? 'error' : value === 'warn' || value === 'warning' ? 'warn' : value === 'info' ? 'ok' : '';
    },

    logFields(fields) {
      if (!fields) return '';
      // Caddy fields may contain arbitrary headers, bodies, and query credentials.
      const summary = {};
      for (const key of visibleLogFields) {
        if (['string', 'number', 'boolean'].includes(typeof fields[key])) summary[key] = fields[key];
      }
      if (fields.request) {
        const request = {};
        for (const key of ['client_ip', 'remote_ip', 'method', 'host', 'proto', 'uri']) {
          if (typeof fields.request[key] === 'string') request[key] = key === 'uri' ? fields.request[key].split(/[?#]/, 1)[0] : fields.request[key];
        }
        if (Object.keys(request).length) summary.request = request;
      }
      return Object.keys(summary).length ? JSON.stringify(summary, null, 2) : '';
    },

    certificateName(certificate) {
      return certificate?.subjects?.[0] || certificate?.certificateFile?.split('/').pop() || '-';
    },

    listenerLabel(id) {
      const listener = this.listeners().find((candidate) => candidate.id === id);
      if (!listener) return id || '-';
      return `${listener.name} · ${listener.protocol.toUpperCase()}://${listener.hostname}:${listener.port}`;
    },

    backendPoolLabel(id) {
      return this.backendPools().find((candidate) => candidate.id === id)?.name || id || '-';
    },

    servingHealth() {
      const runtime = this.status?.runtime;
      return runtime && Object.hasOwn(runtime, 'routeHealth') ? runtime.routeHealth : this.lastReconcile().routeHealth;
    },

    routingRuleHealth(rule) {
      const probes = this.servingHealth();
      const health = probes?.find((item) => item.routeId === rule.id);
      if (health) return {
        text: this.t(health.healthy ? 'status.healthy' : 'status.unhealthy'), className: health.healthy ? 'ok' : 'error',
        detail: health.error || '', checkedAt: health.checkedAt
      };
      const state = this.status?.routing?.ruleStates?.[rule.id];
      return { text: this.t(probes !== null && (state === 'added' || (!rule.enabled && state === 'unchanged')) ? 'routes.notServing' : 'status.unknown'), className: '', detail: '' };
    },

    routingRuleDraft(rule) {
      const state = this.status?.routing?.ruleStates?.[rule.id];
      if (state === 'added' || state === 'changed') return { text: this.t('changes.' + state), className: 'warn' };
      return { text: this.t(state === 'unchanged' ? 'routes.unchanged' : 'status.unknown'), className: '' };
    },

    ruleEndpoint(rule) {
      const listener = this.listeners().find((item) => item.id === rule.listenerId);
      if (!listener) return rule.name || rule.id;
      const port = Number(listener.port);
      const standard = port === (listener.protocol === 'https' ? 443 : 80);
      return listener.hostname + (standard ? '' : ':' + port) + (rule.pathPrefix || '/');
    },

    ruleUpstreams(rule) {
      const pool = this.backendPools().find((item) => item.id === rule.backendPoolId);
      return (pool?.targets || []).map((target) => (rule.backendProtocol || 'http') + '://' + formatBackendTarget({ ...target, port: target.port || rule.backendPort }));
    },

    sampleTime(time) {
      return this.isUnsetTime(time) ? this.t('status.unknown') : this.formatDate(time);
    },

    healthSampleTime() {
      return (this.servingHealth() || []).reduce((latest, item) =>
        !this.isUnsetTime(item.checkedAt) && (!latest || Date.parse(item.checkedAt) > Date.parse(latest)) ? item.checkedAt : latest, '');
    },

    revisionPair(routing = this.status?.routing) {
      const unknown = this.t('status.unknown');
      return this.format('runtime.revisionPair', { desired: routing?.desiredRevision ?? unknown, applied: routing?.appliedRevision ?? unknown });
    },

    runtimeReadyText() {
      const runtime = this.status?.runtime;
      if (runtime?.unconfirmed) return this.t('runtime.unconfirmed');
      return this.t(runtime?.ready == null ? 'status.unknown' : runtime.ready ? 'runtime.ready' : 'runtime.notReady');
    },

    confirmedText() {
      const runtime = this.status?.runtime;
      return this.format('runtime.confirmed', { revision: runtime?.confirmedRevision ?? this.t('status.unknown'), time: this.sampleTime(runtime?.confirmedAt) });
    },

    dashboardActions() {
      if (!this.status) return [];
      const actions = [];
      const reconcile = this.lastReconcile();
      const runtime = this.status.runtime || {};
      if (runtime.unconfirmed) {
        actions.push({ text: this.t('dashboard.unconfirmed'), time: reconcile.finishedAt, label: this.t('actions.retryReconcile'), command: 'retry', tone: 'warn' });
      } else if (!this.isUnsetTime(reconcile.finishedAt) && (reconcile.error || reconcile.azure?.error || !reconcile.caddyLoaded)) {
        const partial = reconcile.caddyLoaded && reconcile.committed !== false && Boolean(reconcile.azure?.error);
        actions.push({ text: this.t(partial ? 'dashboard.cloudIssue' : 'dashboard.reconcileIssue'), time: reconcile.finishedAt,
          label: this.t('actions.retryReconcile'), command: 'retry', tone: 'warn' });
      }
      const unhealthy = (this.servingHealth() || []).filter((item) => !item.healthy);
      if (unhealthy.length) {
        actions.push({ text: this.format('dashboard.upstreamIssue', { count: unhealthy.length, hosts: unhealthy.map((item) => item.host || item.routeId).join(', ') }),
          time: this.healthSampleTime(), label: this.t('nav.logs'), view: 'logs', tone: 'warn' });
      }
      for (const certificate of runtime.certificateAlerts || []) {
        actions.push({ text: this.format('dashboard.certIssue', { subjects: certificate.subjects.join(', '), state: this.certificateState(certificate).text,
          time: this.sampleTime(certificate.notAfter) }), time: runtime.certificateScannedAt, label: this.t('nav.certificates'), view: 'certificates', tone: 'warn' });
      }
      if (runtime.certificateAlerts == null) {
        actions.push({ text: this.t('dashboard.certUnknown'), time: runtime.certificateScannedAt, label: this.t('nav.certificates'), view: 'certificates' });
      }
      if (this.routingChangesPending()) {
        actions.push({ text: this.t('dashboard.draft'), time: this.lastUpdated, label: this.reviewButtonText(), command: 'review' });
      } else if (this.routingRules().length === 0) {
        actions.push({ text: this.t('dashboard.noRoutes'), label: this.t('actions.addRoute'), view: 'routes' });
      }
      const docker = this.status.docker || {};
      if (docker.enabled && (!docker.active || reconcile.discoveryWarning)) {
        actions.push({
          text: this.format('dashboard.dockerIssue', { details: this.translateBackendText(reconcile.discoveryWarning || docker.reason || this.t('status.unavailable')) }),
          label: this.t('actions.reviewDiscovery'),
          view: 'discovery',
          tone: 'warn'
        });
      }
      const azure = this.status.azure || {};
      if (azure.enabled && !azure.configured) {
        actions.push({
          text: this.format('dashboard.azureIssue', { details: this.listText(azure.missingSettings) }),
          label: this.t('actions.reviewPlatform'),
          view: 'platform',
          tone: 'warn'
        });
      }
      return actions;
    },

    runDashboardAction(action, opener) {
      if (action.command === 'retry') {
        return this.retryApplied();
      } else if (action.command === 'review') {
        return this.openReview('apply', opener);
      } else if (action.view) {
        if (action.view === 'routes') this.routeSection = 'routingRules';
        this.setActiveView(action.view);
      }
    },

    lastReconcile() {
      return this.status?.lastReconcile || {};
    },

    dockerActiveText() {
      const docker = this.status?.docker;
      if (docker?.active) return this.t('status.active');
      return docker?.enabled ? this.t('status.unavailable') : this.t('status.disabled');
    },

    caddyLoadedText() {
      if (this.status?.runtime?.unconfirmed) return this.t('runtime.unconfirmed');
      const reconcile = this.lastReconcile();
      if (reconcile.caddyLoaded) return this.t('status.loaded');
      if (reconcile.error || !this.isUnsetTime(reconcile.finishedAt)) return this.t('status.failed');
      return this.t('status.notRun');
    },

    reconcileDetails() {
      const reconcile = this.lastReconcile();
      const azure = reconcile.azure || {};
      const sampled = !this.isUnsetTime(reconcile.finishedAt);
      const count = (value) => sampled && value != null ? value : this.t('status.unknown');
      return this.detailList({
        [this.t('details.started')]: this.formatDate(reconcile.startedAt),
        [this.t('details.finished')]: this.formatDate(reconcile.finishedAt),
        [this.t('details.explicit')]: count(reconcile.explicitRoutes),
        [this.t('details.discovered')]: count(reconcile.discoveredRoutes),
        [this.t('details.applied')]: count(reconcile.appliedRoutes),
        [this.t('details.healthChecks')]: count(reconcile.healthChecks),
        [this.t('details.unhealthyRoutes')]: count(reconcile.unhealthyRoutes),
        ...(this.status?.azure?.enabled ? {
          [this.t('details.azureDns')]: count(azure.dnsRecords),
          [this.t('details.dnsDeleted')]: count(azure.dnsDeleted),
          [this.t('details.azureNsg')]: count(azure.nsgRules),
          [this.t('details.nsgDeleted')]: count(azure.nsgDeleted)
        } : {}),
        [this.t('details.error')]: reconcile.error || azure.error || this.t('status.none')
      });
    },

    dockerDetails() {
      const docker = this.status?.docker || {};
      return this.detailList({
        [this.t('details.active')]: this.yesNo(docker.active),
        [this.t('details.enabled')]: this.yesNo(docker.enabled),
        [this.t('details.profile')]: this.deploymentLabel(),
        [this.t('details.socket')]: docker.socketPath || '-',
        [this.t('details.endpoint')]: docker.endpoint || '-',
        [this.t('details.reason')]: this.translateBackendText(this.discoveryWarning || docker.reason || '-'),
        [this.t('details.nextActions')]: this.listText(docker.nextActions)
      });
    },

    networkDetails() {
      const azure = this.status?.azure || {};
      const reconcileAzure = this.status?.lastReconcile?.azure || {};
      return this.detailList({
        [this.t('details.enabled')]: this.yesNo(azure.enabled),
        [this.t('details.configured')]: this.yesNo(azure.configured),
        [this.t('details.manageDns')]: azure.enabled ? this.yesNo(azure.manageDNS) : this.t('status.inactive'),
        [this.t('details.manageNsg')]: azure.enabled ? this.yesNo(azure.manageNSG) : this.t('status.inactive'),
        [this.t('details.mode')]: this.deploymentLabel(),
        [this.t('details.capabilities')]: this.listText(azure.capabilities),
        [this.t('details.missingSettings')]: this.listText(azure.missingSettings),
        [this.t('details.publicIp')]: reconcileAzure.publicIpAddress || '-',
        [this.t('details.dnsUpserts')]: reconcileAzure.dnsRecords ?? 0,
        [this.t('details.nsgUpserts')]: reconcileAzure.nsgRules ?? 0,
        [this.t('details.warnings')]: this.listText([...(azure.warnings || []), ...(reconcileAzure.warnings || [])]) || this.t('status.none'),
        [this.t('details.nextActions')]: this.listText(azure.nextActions)
      });
    },

    runtimeDetails() {
      const health = this.status?.health || {};
      const security = this.status?.security || {};
      const audit = this.status?.audit || {};
      return this.detailList({
        [this.t('details.healthEnabled')]: this.yesNo(health.enabled),
        [this.t('details.healthTimeout')]: health.timeoutSeconds ? health.timeoutSeconds + 's' : '-',
        [this.t('details.securityEnabled')]: this.yesNo(security.enabled),
        [this.t('details.securityBodyLimit')]: this.formatBytes(security.maxRequestBodyBytes),
        [this.t('details.securityDeniedMethods')]: this.listText(security.deniedMethods),
        [this.t('details.securityDeniedPaths')]: this.listText(security.deniedPathPrefixes),
        [this.t('details.securityAllowedCidrs')]: this.listText(security.allowedCidrs),
        [this.t('details.securityBlockedCidrs')]: this.listText(security.blockedCidrs),
        [this.t('details.auditEnabled')]: this.yesNo(audit.enabled),
        [this.t('details.auditFile')]: audit.file || '-'
      });
    },

    detailList(items) {
      return Object.entries(items).map(([label, value]) => ({ label, value: String(value) }));
    },

    tcpPorts(container) {
      return (container.ports || []).filter((port) => port.type === 'tcp' && port.privatePort);
    },

    portsText(container) {
      return (container.ports || []).map((port) => port.privatePort + '/' + port.type).join(', ') || '-';
    },

    containerStatusText(container) {
      const key = 'status.' + String(container.state || '').toLowerCase();
      const translated = this.t(key);
      return translated === key ? container.status || container.state || '-' : translated;
    },

    defaultHost(container) {
      return container.labels?.['caddy.host'] || this.slug(container.name) + '.localhost';
    },

    exposureClass(value) {
      return value === 'protected' ? 'warn' : value === 'internal' ? '' : 'ok';
    },

    exposureLabel(value) {
      return this.t('exposure.' + (value || 'public'));
    },

    sourceLabel(value) {
      const key = 'source.' + (value || 'explicit');
      return this.t(key) === key ? value : this.t(key);
    },

    yesNo(value) {
      return value ? this.t('status.yes') : this.t('status.no');
    },

    listText(values) {
      return (values || []).map((value) => this.translateBackendText(value)).join(', ') || '-';
    },

    formatBytes(value) {
      const bytes = Number(value) || 0;
      if (bytes === 0) return this.t('status.none');
      if (bytes % (1024 * 1024) === 0) return bytes / (1024 * 1024) + ' MiB';
      if (bytes % 1024 === 0) return bytes / 1024 + ' KiB';
      return bytes + ' B';
    },

    formatDate(value) {
      if (this.isUnsetTime(value)) return '-';
      const date = new Date(value);
      return Number.isNaN(date.getTime()) ? value : date.toLocaleString(this.locale);
    },

    isUnsetTime(value) {
      return isUnsetTime(value);
    },

    certificateState(certificate) {
      const states = {
        valid: { text: this.t('status.valid'), className: 'ok' },
        renewal_due: { text: this.t('status.renewalDue'), className: 'warn' },
        expired: { text: this.t('status.expired'), className: 'error' },
        not_yet_valid: { text: this.t('status.notYetValid'), className: 'warn' }
      };
      return states[certificate?.state] || { text: this.t('status.unknown'), className: '' };
    },

    formatCertificateRemaining(value) {
      const seconds = Number(value);
      if (!Number.isFinite(seconds)) return '-';
      const absolute = Math.abs(seconds);
      const unit = absolute >= 86400 ? 'day' : absolute >= 3600 ? 'hour' : 'minute';
      const divisor = unit === 'day' ? 86400 : unit === 'hour' ? 3600 : 60;
      const amount = seconds < 0 ? Math.floor(seconds / divisor) : Math.ceil(seconds / divisor);
      return new Intl.RelativeTimeFormat(this.locale, { numeric: 'always' }).format(amount, unit);
    },

    shortFingerprint(value) {
      const fingerprint = String(value || '');
      return fingerprint ? fingerprint.match(/.{1,2}/g).join(':') : '-';
    },

    translateBackendText(value) {
      const text = String(value ?? '');
      const key = backendMessageKeys.get(text);
      if (key) return this.t(key);
      if (this.locale === 'zh-CN') {
        const hostMatch = text.match(/^host "([^"]+)" must be a fully qualified DNS name$/);
        if (hostMatch) return `主机名“${hostMatch[1]}”必须是完整域名`;
      }
      return text;
    },

    t(key) {
      return messages[this.locale]?.[key] || messages.en[key] || key;
    },

    format(key, values) {
      return Object.entries(values || {}).reduce((text, [name, value]) => text.replaceAll('{' + name + '}', () => String(value)), this.t(key));
    },

    slug(value) {
      return String(value).toLowerCase().replace(/[^a-z0-9.-]+/g, '-').replace(/^[.-]+|[.-]+$/g, '') || 'service';
    },

    clearMessages() {
      this.alert = '';
      this.notice = '';
    },

    busy() {
      return this.isRefreshing || this.isActing || this.detailLoading || this.logsLoading;
    },

    showAlert(message) {
      this.notice = '';
      this.alert = this.translateBackendText(message);
    },

    showNotice(message) {
      this.notice = message;
    },

    openLogin() {
      const dialog = this.$refs.loginDialog;
      if (dialog && !dialog.open) dialog.showModal();
    },

    closeLogin() {
      const dialog = this.$refs.loginDialog;
      if (dialog && dialog.open) dialog.close();
    }
  }));
});

function emptyListenerForm() {
  return { name: '', hostname: '', protocol: 'https', port: 443 };
}

function emptyBackendPoolForm() {
  return { name: '', targetsText: '' };
}

function emptyRoutingRuleForm() {
  return {
    name: '', listenerId: '', backendPoolId: '', backendPort: 80, backendProtocol: 'http',
    backendHostHeader: '', pathPrefix: '', healthPath: '', exposure: 'public', enabled: true
  };
}

function headerValue(headers, name) {
  const key = Object.keys(headers || {}).find((candidate) => candidate.toLowerCase() === name.toLowerCase());
  return key ? headers[key] : '';
}

function routingRuleHeaders(existing, backendHostHeader) {
  const headers = { ...(existing || {}) };
  Object.keys(headers).forEach((name) => {
    if (name.toLowerCase() === 'host') delete headers[name];
  });
  const value = String(backendHostHeader || '').trim();
  if (value) headers.Host = value;
  return headers;
}

function emptySecurityForm() {
  return {
    enabled: true, maxRequestBodyMiB: 10, deniedMethodsText: '', deniedPathsText: '',
    allowedCidrsText: '', blockedCidrsText: '', internalSourceRangesText: '',
    allowBearerToken: true, allowAdminTokenHeader: true
  };
}

function emptySystemForm() {
  return {
    deploymentMode: 'container-socket', adminToken: '', azureEnabled: false,
    azureManageDNS: true, azureManageNSG: true, azureSubscriptionId: '', azureResourceGroup: '',
    azureDNSZonesText: '', azureNSGResourceGroup: '', azureNSGName: '', azurePublicIP: '', azureNSGPriority: 120,
    azureNSGSourcesText: '*'
  };
}

function parseList(value) {
  return [...new Set(String(value || '').split(/[\n,]+/).map((item) => item.trim()).filter(Boolean))];
}

const bytesPerMebibyte = 1024 * 1024;
const adminTokenPattern = /^[A-Za-z0-9._~-]{32,512}$/;

function mebibytesToBytes(value) {
  if (value === null || value === undefined || typeof value === 'boolean' || String(value).trim() === '') return null;
  const mebibytes = Number(value);
  if (!Number.isFinite(mebibytes) || mebibytes < 0) return null;
  const bytes = Math.round(mebibytes * bytesPerMebibyte);
  return Number.isSafeInteger(bytes) ? bytes : null;
}

function bytesToMebibytes(value) {
  const bytes = Number(value);
  if (!Number.isFinite(bytes) || bytes <= 0) return 0;
  // Seven decimals keep the display short while still round-tripping to the exact byte count.
  return Number((bytes / bytesPerMebibyte).toFixed(7));
}

function validAdminToken(value) {
  return adminTokenPattern.test(String(value || ''));
}

// Go encodes an unset time.Time as 0001-01-01T00:00:00Z.
function isUnsetTime(value) {
  if (value === null || value === undefined || value === '') return true;
  const date = new Date(value);
  return !Number.isNaN(date.getTime()) && date.getUTCFullYear() <= 1;
}

function parseAzureDNSZones(value, defaultResourceGroup) {
  return String(value || '').split('\n').map((line) => line.trim()).filter(Boolean).map((line) => {
    const [name, resourceGroup] = line.split('|', 2).map((part) => part.trim());
    return { name, resourceGroup: resourceGroup || defaultResourceGroup };
  });
}

function formatAzureDNSZones(zones, legacyZoneName, defaultResourceGroup) {
  const values = [...(zones || [])];
  if (legacyZoneName && !values.some((zone) => zone.name === legacyZoneName)) {
    values.push({ name: legacyZoneName, resourceGroup: defaultResourceGroup });
  }
  return values.map((zone) => zone.resourceGroup && zone.resourceGroup !== defaultResourceGroup ? `${zone.name} | ${zone.resourceGroup}` : zone.name).join('\n');
}

function parseBackendTargets(value) {
  return String(value || '').split(/[\n,]+/).map((line) => line.trim()).filter(Boolean).map((line) => {
    if (line.startsWith('[')) {
      const closingBracket = line.indexOf(']');
      if (closingBracket > 0) {
        const address = line.slice(1, closingBracket);
        const portText = line.slice(closingBracket + 1).replace(/^:/, '');
        const port = Number(portText);
        return portText && Number.isInteger(port) ? { address, port } : { address };
      }
    }
    const firstColon = line.indexOf(':');
    const lastColon = line.lastIndexOf(':');
    if (firstColon > 0 && firstColon === lastColon) {
      const port = Number(line.slice(lastColon + 1));
      if (Number.isInteger(port)) return { address: line.slice(0, lastColon), port };
    }
    return { address: line };
  });
}

function formatBackendTarget(target) {
  const address = String(target?.address || '');
  const port = Number(target?.port) || 0;
  if (!port) return address;
  return (address.includes(':') ? `[${address}]` : address) + ':' + port;
}

function emptyCertificateForm() {
  return {
    issuer: 'letsencrypt', email: '', staging: false, caDirectory: '', subjectsText: '', dnsProvider: '',
    renewalWindowRatio: 1 / 3,
    azureSubscriptionId: '', azureResourceGroup: '', azureAuthentication: 'managedidentity',
    azureTenantId: '', azureClientId: '', azureClientSecret: '', clientSecretConfigured: false,
    runtimeOnly: true, persisted: false
  };
}

function emptyCertificateRuntime() {
  return { available: false, storageDirectory: '', scannedAt: '', certificates: [], warnings: [], error: '', policyKnown: false, policyError: '', managedSubjects: [], events: [] };
}
