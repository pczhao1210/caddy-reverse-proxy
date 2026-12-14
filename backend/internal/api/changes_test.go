package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aidockerfarm/gateway/internal/caddy"
	"github.com/aidockerfarm/gateway/internal/certificate"
	appconfig "github.com/aidockerfarm/gateway/internal/config"
	"github.com/aidockerfarm/gateway/internal/model"
	"github.com/aidockerfarm/gateway/internal/reconcile"
	"github.com/aidockerfarm/gateway/internal/routes"
)

type reviewFixture struct {
	t          *testing.T
	cfg        model.AppConfig
	path       string
	store      *routes.Store
	loader     *transactionLoader
	cloud      *transactionAzureManager
	reconciler *reconcile.Reconciler
	handler    http.Handler
}

func newReviewFixture(t *testing.T, path string) *reviewFixture {
	t.Helper()
	cfg := settingsTestConfig()
	cfg.Gateway.HTTPListen, cfg.Gateway.HTTPSListen = ":80", ":443"
	cfg.Control.ManagementHost = "console.example.test"
	cfg.Azure = model.AzureConfig{Enabled: true, ManageDNS: true, ManageNSG: true, ResourceGroup: "fixture", DNSZoneName: "example.test"}
	f := &reviewFixture{t: t, cfg: cfg, path: path, store: routes.NewStore(path), loader: &transactionLoader{}, cloud: &transactionAzureManager{}}
	if err := f.store.Load(); err != nil {
		t.Fatal(err)
	}
	f.reconciler = reconcile.New(reconcile.Options{Config: cfg, Store: f.store, Renderer: caddy.NewRenderer(cfg), Loader: f.loader, AzureManager: f.cloud})
	f.handler = NewServer(Options{Config: cfg, Store: f.store, Reconciler: f.reconciler, SettingsStore: &testSettingsStore{}, CertificateStore: &testCertificateStore{}}).Handler()
	return f
}

func (f *reviewFixture) request(method, path, body string, status int, out any) []byte {
	f.t.Helper()
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, authenticatedRequest(method, path, body, f.cfg.Auth.AdminToken))
	if response.Code != status {
		f.t.Fatalf("%s %s: got %d, want %d", method, path, response.Code, status)
	}
	if out != nil {
		if err := json.Unmarshal(response.Body.Bytes(), out); err != nil {
			f.t.Fatal(err)
		}
	}
	return response.Body.Bytes()
}

func (f *reviewFixture) review(mode string) (p changePreview) {
	f.t.Helper()
	data := f.request("GET", "/api/changes?mode="+mode, "", 200, &p)
	if p.Mode != mode || p.ReviewID == "" || bytes.Contains(data, []byte(f.cfg.Auth.AdminToken)) || bytes.Contains(data, []byte("private-fixture-marker")) {
		f.t.Fatal("preview not bound or not redacted")
	}
	return p
}

func (f *reviewFixture) confirm(action string, p changePreview, status int) (result model.ReconcileResult) {
	f.t.Helper()
	body, err := json.Marshal(map[string]string{"mode": p.Mode, "reviewId": p.ReviewID})
	if err != nil {
		f.t.Fatal(err)
	}
	f.request("POST", "/api/changes/"+action, string(body), status, &result)
	return result
}

func (f *reviewFixture) stage(host string) {
	f.t.Helper()
	set := configurationTestResources(host, "127.0.0.1")
	set.RoutingRules[0].Headers = map[string]string{"X-Business": "private-fixture-marker"}
	if err := f.store.ReplaceResources(set); err != nil {
		f.t.Fatal(err)
	}
}

type pausedChecks struct {
	health, cloud, resume chan struct{}
}

func (p pausedChecks) Check(ctx context.Context, _ []model.RouteConfig) []model.RouteHealthStatus {
	close(p.health)
	select {
	case <-p.resume:
	case <-ctx.Done():
	}
	return nil
}

func (p pausedChecks) Reconcile(ctx context.Context, _ []model.RouteConfig) model.AzureResult {
	close(p.cloud)
	select {
	case <-p.resume:
	case <-ctx.Done():
	}
	return model.AzureResult{Enabled: true}
}

func TestPostCommitChecksDoNotBlockDraftOrReview(t *testing.T) {
	for _, operation := range []string{"reviewed", "live", "retry"} {
		t.Run(operation, func(t *testing.T) {
			f := newReviewFixture(t, "")
			checks := pausedChecks{make(chan struct{}), make(chan struct{}), make(chan struct{}, 2)}
			defer close(checks.resume)
			f.reconciler = reconcile.New(reconcile.Options{Config: f.cfg, Store: f.store, Loader: f.loader,
				Renderer: caddy.NewRenderer(f.cfg), HealthChecker: checks, AzureManager: checks})
			f.handler = NewServer(Options{Config: f.cfg, Store: f.store, Reconciler: f.reconciler, CertificateStore: &testCertificateStore{}}).Handler()
			method, path, body := "POST", "/api/reconcile/retry", ""
			if operation == "reviewed" {
				f.stage("live.example.test")
				path = "/api/changes/apply"
				body = `{"mode":"apply","reviewId":"` + f.review("apply").ReviewID + `"}`
			} else if operation == "live" {
				method, path, body = "PUT", "/api/certificate", `{"issuer":"letsencrypt"}`
			}
			request := func(method, path, body string) <-chan int {
				done := make(chan int, 1)
				go func() {
					w := httptest.NewRecorder()
					f.handler.ServeHTTP(w, authenticatedRequest(method, path, body, f.cfg.Auth.AdminToken))
					done <- w.Code
				}()
				return done
			}
			publishing := request(method, path, body)
			for i, entered := range []chan struct{}{checks.health, checks.cloud} {
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("post-commit check not reached")
				}
				var response <-chan int
				if i == 0 {
					response = request("POST", "/api/listeners", `{"name":"new","hostname":"draft.example.test"}`)
				} else {
					response = request("GET", "/api/changes", "")
				}
				select {
				case code := <-response:
					if code != []int{201, 200}[i] {
						t.Fatalf("operation %d: status %d", i, code)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("post-commit check held the API mutation lock")
				}
				checks.resume <- struct{}{}
			}
			if code := <-publishing; code != 200 || !f.store.Pending() {
				t.Fatalf("publication lost a later draft: status=%d", code)
			}
		})
	}
}

func TestReviewedPublishRetryDiscardAndRollbackAcrossRestart(t *testing.T) {
	f := newReviewFixture(t, filepath.Join(t.TempDir(), "routes.json"))
	f.stage("first.example.test")
	if result := f.confirm("apply", f.review("apply"), 200); !result.Committed {
		t.Fatal(result.Error)
	}
	first := f.store.AppliedSnapshot().Revision
	f.stage("second.example.test")
	before := bytes.Clone(f.loader.active)
	disk, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	calls := f.cloud.calls
	review := f.review("apply")
	after, err := os.ReadFile(f.path)
	if err != nil || !bytes.Equal(disk, after) || !bytes.Equal(before, f.loader.active) || calls != f.cloud.calls {
		t.Fatal("preview changed disk, runtime or Azure")
	}
	if !slices.Equal(review.Network.DNSRemoved, []string{"first.example.test"}) || !slices.Equal(review.Network.SubjectsAdded, []string{"second.example.test"}) || len(review.Network.PortsRemoved) != 0 {
		t.Fatalf("unexpected local intent: %+v", review.Network)
	}
	f.request("PUT", "/api/listeners/listener-test", `{"name":"Edit","hostname":"third.example.test","port":9443,"protocol":"https"}`, 200, nil)
	f.confirm("apply", review, 409)
	f.confirm("discard", review, 409)
	f.cloud.err = "fixture cloud unavailable"
	review = f.review("apply")
	if !slices.Equal(review.Network.PortsAdded, []int{9443}) {
		t.Fatal("missing NSG port impact")
	}
	result := f.confirm("apply", review, 200)
	if !result.Committed || !result.CaddyLoaded || result.Azure.Error == "" || f.store.Pending() {
		t.Fatal("cloud failure hid or reverted local commit")
	}

	f.stage("draft.example.test")
	f.request("GET", "/api/changes?mode=rollback", "", 409, nil)
	f.cloud.err = ""
	f.request("POST", "/api/reconcile/retry", "", 200, &result)
	if !f.store.Pending() || bytes.Contains(f.loader.active, []byte("draft.example.test")) || !bytes.Contains(f.loader.active, []byte("third.example.test")) {
		t.Fatal("retry published the draft")
	}
	f.confirm("discard", f.review("apply"), 200)
	f.request("POST", "/api/reconcile", "", 200, nil) // A no-change reconciliation must not rotate history.
	f.request("PUT", "/api/listeners/listener-test", `{"name":"Edit","hostname":"third.example.test","port":9443,"protocol":"https"}`, 200, nil)
	timestampOnly := f.review("apply")
	if len(timestampOnly.Changes) != 0 || timestampOnly.DesiredRevision == timestampOnly.AppliedRevision {
		t.Fatal("expected a new draft revision without semantic changes")
	}
	if result := f.confirm("apply", timestampOnly, 200); !result.Committed {
		t.Fatal(result.Error)
	}
	restarted := newReviewFixture(t, f.path)
	if restarted.store.Pending() {
		t.Fatal("discard not persisted")
	}
	_, current, previous := restarted.store.Versions()
	if previous == nil || previous.Revision != first {
		t.Fatal("rollback point did not survive reconciliation and restart")
	}
	restarted.loader.fault = "load"
	reverse := restarted.review("rollback")
	if r := restarted.confirm("apply", reverse, 200); r.Committed || restarted.store.Pending() {
		t.Fatal("failed rollback overwrote desired state")
	}
	if r := restarted.confirm("apply", reverse, 200); !r.Committed {
		t.Fatal(r.Error)
	}
	desired, restored, old := restarted.store.Versions()
	if restarted.store.Pending() || desired.Revision != current.Revision+1 || restored.Routes[0].Host != "first.example.test" || old.Revision != current.Revision {
		t.Fatal("rollback did not restore the reviewed resources as a new revision")
	}
}

func TestLargeBundleCanBeReviewedPublishedAndReduced(t *testing.T) {
	f := newReviewFixture(t, "")
	resources := configurationTestResources("app.example.test", "127.0.0.1")
	rule := resources.RoutingRules[0]
	rule.Exposure = "protected"
	resources.RoutingRules = nil
	for i := range 2000 {
		rule.ID = fmt.Sprintf("rule-%05d", i)
		rule.Name = "Application " + rule.ID
		rule.PathPrefix = fmt.Sprintf("/app/%d", i)
		resources.RoutingRules = append(resources.RoutingRules, rule)
	}
	settings := appconfig.SettingsFromConfig(f.cfg)
	settings.Security.DeniedMethods = []string{"TRACE", "CONNECT"}
	data, err := appconfig.ExportConfigurationBundle(resources, settings, f.cfg.Gateway.Certificate, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.request("POST", "/api/settings/configuration", string(data), 200, nil)
	if result := f.confirm("apply", f.review("apply"), 200); !result.Committed || result.AppliedRoutes != 2000 {
		t.Fatalf("large apply failed: %s", result.Error)
	}
	exported := f.request("GET", "/api/settings/configuration", "", 200, nil)
	roundTrip, err := appconfig.ParseConfigurationBundle(exported)
	if err != nil || len(roundTrip.Routes.RoutingRules) != 2000 {
		t.Fatal("cannot read exported routing set", err)
	}
	roundTrip.Routes.RoutingRules = roundTrip.Routes.RoutingRules[:1]
	if err := f.store.ReplaceResources(roundTrip.Routes); err != nil {
		t.Fatal(err)
	}
	if result := f.confirm("apply", f.review("apply"), 200); !result.Committed || result.AppliedRoutes != 1 {
		t.Fatalf("could not shrink configuration: %s", result.Error)
	}
}

func TestEmptyHeadersDoNotOverwriteRollbackPoint(t *testing.T) {
	f := newReviewFixture(t, filepath.Join(t.TempDir(), "routes.json"))
	for _, host := range []string{"first.example.test", "second.example.test"} {
		if err := f.store.ReplaceResources(configurationTestResources(host, "127.0.0.1")); err != nil {
			t.Fatal(err)
		}
		if r := f.confirm("apply", f.review("apply"), 200); !r.Committed {
			t.Fatal(r.Error)
		}
	}
	_, _, previous := f.store.Versions()
	rule := f.store.RoutingRules()[0]
	rule.Headers = map[string]string{}
	if _, err := f.store.ReplaceRoutingRule(rule); err != nil {
		t.Fatal(err)
	}
	p := f.review("apply")
	if len(p.Changes) != 0 {
		t.Fatal("empty headers appear as a routing change")
	}
	if r := f.confirm("apply", p, 200); !r.Committed {
		t.Fatal(r.Error)
	}
	if _, _, next := f.store.Versions(); next == nil || next.Revision != previous.Revision {
		t.Fatal("lost rollback point")
	}
}

func TestOrdinaryApplyLostAcknowledgment(t *testing.T) {
	for _, fault := range []string{"acknowledgment", "restore-failure"} {
		t.Run(fault, func(t *testing.T) {
			f := newReviewFixture(t, "")
			f.stage("active.example.test")
			f.request("POST", "/api/reconcile", "", 200, nil)
			old := bytes.Clone(f.loader.active)
			revision := f.store.AppliedSnapshot().Revision
			f.stage("draft.example.test")
			f.loader.fault = fault
			var r model.ReconcileResult
			f.request("POST", "/api/reconcile", "", 200, &r)
			unknown := fault == "restore-failure"
			c := f.reconciler.RuntimeConfirmation()
			if r.Committed || !f.store.Pending() || f.store.AppliedSnapshot().Revision != revision || r.RuntimeUnconfirmed != unknown ||
				c.Unconfirmed != unknown || (c.ConfirmedRevision == nil) != unknown || bytes.Equal(old, f.loader.active) == unknown {
				t.Fatal("ambiguous response reported the wrong runtime, persisted state or confirmation")
			}
			if unknown && !strings.Contains(r.Error, "restore previous runtime") {
				t.Fatal("missing restoration error")
			}
			f.request("POST", "/api/reconcile/retry", "", 200, nil)
			if !bytes.Equal(old, f.loader.active) || f.reconciler.RuntimeConfirmation().Unconfirmed || !f.store.Pending() {
				t.Fatal("applied-only recovery failed")
			}
		})
	}
}

func TestReplacingAndDiscardingImportPreservesPreexistingDraft(t *testing.T) {
	f := newReviewFixture(t, filepath.Join(t.TempDir(), "routes.json"))
	f.stage("live.example.test")
	f.request("POST", "/api/reconcile", "", 200, nil)
	f.stage("local.example.test")
	wanted := f.store.DesiredSnapshot()
	settings := appconfig.SettingsFromConfig(f.cfg)
	settings.Security.MaxRequestBodyBytes++
	settings.Auth.Required = false
	set := configurationTestResources("console.example.test", "127.0.0.1")
	data, err := appconfig.ExportConfigurationBundle(set, settings, f.cfg.Gateway.Certificate, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.request("POST", "/api/settings/configuration", string(data), 200, nil)
	p := f.review("apply")
	if !p.ImportPending || !slices.Contains(p.Ignored, "rule-test") || !slices.ContainsFunc(p.Changes, func(c routes.Change) bool { return c.Kind == "settings" && c.ID == "security" }) {
		t.Fatal("import lost non-routing or ignored-rule effects")
	}
	f.request("POST", "/api/settings/configuration", string(data), 200, nil)
	f.confirm("discard", p, 409)
	f.confirm("discard", f.review("apply"), 200)
	if !f.store.Pending() || f.store.Staged() || f.store.List()[0].Host != "local.example.test" || f.store.DesiredSnapshot().Revision != wanted.Revision ||
		!bytes.Contains(f.loader.active, []byte("live.example.test")) {
		t.Fatal("canceling import lost local draft or changed live traffic")
	}
	reloaded := newReviewFixture(t, f.path)
	if reloaded.store.List()[0].Host != "local.example.test" {
		t.Fatal("cancel changed persisted routing")
	}
}

func TestOverviewReportsOnlySampledManagedCertificateAlerts(t *testing.T) {
	now := time.Now().UTC()
	s := NewServer(Options{})
	if s.runtimeOverview().Alerts != nil || s.runtimeOverview().Ready != nil {
		t.Fatal("unknown state reported as healthy")
	}
	s.cacheCertificateSample(certificate.Snapshot{PolicyKnown: true, ScannedAt: now, Certificates: []certificate.Status{
		{Subjects: []string{"old.example.test"}, State: "expired", Usage: "unreferenced"},
		{Subjects: []string{"api.example.test"}, State: "renewal_due", Usage: "managed"},
		{Subjects: []string{"multi.example.test"}, State: "expired", Usage: "managed"},
		{Subjects: []string{"multi.example.test"}, State: "valid", Usage: "managed"},
	}}, nil, []string{"api.example.test", "multi.example.test"}, 0)
	out := s.runtimeOverview()
	if out.Alerts == nil || len(*out.Alerts) != 1 || (*out.Alerts)[0].Subjects[0] != "api.example.test" || !out.ScannedAt.Equal(now) {
		t.Fatal("historical or ambiguous inventory raised an active alert")
	}
	s.applyLiveConfig(s.configSnapshot())
	s.cacheCertificateSample(certificate.Snapshot{PolicyKnown: true, ScannedAt: now.Add(time.Second)}, nil, nil, 0)
	if s.runtimeOverview().Alerts != nil || s.runtimeOverview().ScannedAt != nil {
		t.Fatal("a scan started before a policy change was published as current")
	}
}

func TestRollbackCannotResurrectAnOldBusinessCredential(t *testing.T) {
	f := newReviewFixture(t, "")
	f.stage("active.example.test")
	f.request("POST", "/api/reconcile", "", 200, nil)
	rule := f.store.RoutingRules()[0]
	rule.Headers["X-Business"] = "replacement-fixture-marker"
	if _, err := f.store.ReplaceRoutingRule(rule); err != nil {
		t.Fatal(err)
	}
	f.confirm("apply", f.review("apply"), 200)
	data := f.request("GET", "/api/changes?mode=rollback", "", 409, nil)
	if !bytes.Contains(data, []byte("X-Business")) || bytes.Contains(data, []byte("fixture-marker")) || !bytes.Contains(f.loader.active, []byte("replacement-fixture-marker")) {
		t.Fatal("retired upstream credential was exposed or reinstated")
	}
}

func TestReservedPortRejectedAtDraftAndRuntimeBoundaries(t *testing.T) {
	f := newReviewFixture(t, "")
	f.cfg.Control.Listen = "127.0.0.1:18081"
	server := NewServer(Options{Config: f.cfg, Store: f.store, Reconciler: f.reconciler})
	f.handler = server.Handler()
	for _, port := range []string{"8080", "18081", "2019"} {
		f.request("POST", "/api/listeners", `{"name":"conflict","hostname":"bad.example.test","protocol":"https","port":`+port+`}`, 400, nil)
	}
	set := configurationTestResources("bad.example.test", "127.0.0.1")
	set.Listeners[0].Port = 18081
	if err := f.store.ReplaceResources(set); err != nil {
		t.Fatal(err)
	}
	if _, err := caddy.NewRenderer(f.cfg).Render(f.store.List()); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatal("pre-existing reserved listener rendered")
	}
}
