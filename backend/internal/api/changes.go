package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"

	"github.com/aidockerfarm/gateway/internal/azure"
	"github.com/aidockerfarm/gateway/internal/caddy"
	"github.com/aidockerfarm/gateway/internal/model"
	"github.com/aidockerfarm/gateway/internal/routes"
)

type networkChanges struct {
	DNSAdded        []string `json:"dnsAdded"`
	DNSRemoved      []string `json:"dnsRemoved"`
	PortsAdded      []int    `json:"portsAdded"`
	PortsRemoved    []int    `json:"portsRemoved"`
	SubjectsAdded   []string `json:"subjectsAdded"`
	SubjectsRemoved []string `json:"subjectsRemoved"`
}

type changePreview struct {
	Mode            string          `json:"mode"`
	ReviewID        string          `json:"reviewId"`
	DesiredRevision uint64          `json:"desiredRevision"`
	AppliedRevision uint64          `json:"appliedRevision"`
	ImportPending   bool            `json:"importPending"`
	Changes         []routes.Change `json:"changes"`
	Ignored         []string        `json:"ignored"`
	Network         networkChanges  `json:"network"`
}

func importChanges(d *configurationImportDraft) []routes.Change {
	if d == nil {
		return nil
	}
	var changes []routes.Change
	add := func(kind, name string) {
		changes = append(changes, routes.Change{Kind: kind, ID: name, Name: name, Action: "changed"})
	}
	old, next := d.PreviousSettings, d.Settings
	if !reflect.DeepEqual(old.Security, next.Security) || !slices.Equal(old.InternalSourceRanges, next.InternalSourceRanges) {
		add("settings", "security")
	}
	if old.Auth.AllowBearerToken != next.Auth.AllowBearerToken || old.Auth.AllowAdminTokenHeader != next.Auth.AllowAdminTokenHeader {
		add("settings", "protectedRoutes")
	}
	if old.DeploymentMode != next.DeploymentMode || !reflect.DeepEqual(old.DockerEnabled, next.DockerEnabled) {
		add("settings", "deploymentMode")
	}
	if !azureSettingsEqual(old.Azure, next.Azure) {
		add("settings", "azure")
	}
	if !reflect.DeepEqual(d.PreviousCertificatePolicy, d.CertificatePolicy) {
		add("certificate", "issuancePolicy")
	}
	return changes
}

func routingStatus(desired, applied routes.Snapshot, previous *routes.Snapshot, draft *configurationImportDraft) map[string]any {
	var changes []routes.Change
	if desired.Revision != applied.Revision {
		changes = routes.Changes(applied.Resources, desired.Resources)
	}
	states := make(map[string]string, len(desired.Routes))
	modified := make(map[string]bool)
	for _, change := range changes {
		modified[change.Kind+":"+change.ID] = true
		if change.Kind == "rule" {
			states[change.ID] = change.Action
		}
	}
	for _, r := range desired.Routes {
		if _, exists := states[r.ID]; !exists {
			states[r.ID] = "unchanged"
			if modified["listener:"+r.ListenerID] || modified["pool:"+r.BackendPoolID] {
				states[r.ID] = "changed"
			}
		}
	}
	status := map[string]any{"desiredRevision": desired.Revision, "appliedRevision": applied.Revision,
		"changeCount": len(changes) + len(importChanges(draft)), "ruleStates": states}
	if previous != nil {
		status["previousRevision"] = previous.Revision
	}
	return status
}

func difference[T comparable](left, right []T) []T {
	other := make(map[T]bool, len(right))
	for _, value := range right {
		other[value] = true
	}
	out := []T{}
	for _, value := range left {
		if !other[value] {
			out = append(out, value)
		}
	}
	return out
}

// Called under mutationMu. Discovery is a sample, never a live Docker/API call.
// The review binds the explicit snapshot and import identity, not remote state.
func (s *Server) preview(mode string, draft *configurationImportDraft) (changePreview, routes.Snapshot, error) {
	desired, applied, previous := s.store.Versions()
	target := desired
	cfg := s.configSnapshot()
	next := cfg
	importID := ""
	if draft != nil {
		next, importID = draft.LiveConfig, draft.ID
	}
	if mode == "rollback" {
		if draft != nil || desired.Revision != applied.Revision || previous == nil {
			return changePreview{}, routes.Snapshot{}, fmt.Errorf("rollback requires a previous applied routing version and no pending draft")
		}
		if err := routes.CheckRollbackHeaders(applied.Resources, previous.Resources); err != nil {
			return changePreview{}, routes.Snapshot{}, err
		}
		target = *previous
		target.Revision = desired.Revision + 1
	}
	p := changePreview{Mode: mode, DesiredRevision: desired.Revision, AppliedRevision: applied.Revision, ImportPending: draft != nil,
		Changes: append(routes.Changes(applied.Resources, target.Resources), importChanges(draft)...)}
	var discovered []model.RouteConfig
	if source, ok := s.reconciler.(interface{ DiscoveredSnapshot() []model.RouteConfig }); ok {
		discovered = source.DiscoveredSnapshot()
	}
	before := append(applied.Routes, discovered...)
	after := append(slices.Clone(target.Routes), discovered...)
	visible, ignored := next.Control.BusinessRoutes(after)
	p.Ignored = append([]string{}, ignored...)
	for _, rule := range visible {
		if !rule.Enabled {
			p.Ignored = append(p.Ignored, rule.ID)
		}
	}
	slices.Sort(p.Ignored)
	a, b := caddy.CertificateSubjects(cfg, before), caddy.CertificateSubjects(next, after)
	beforeDNS, beforePorts := azure.NetworkIntent(cfg, before)
	afterDNS, afterPorts := azure.NetworkIntent(next, after)
	p.Network = networkChanges{DNSAdded: difference(afterDNS, beforeDNS), DNSRemoved: difference(beforeDNS, afterDNS),
		PortsAdded: difference(afterPorts, beforePorts), PortsRemoved: difference(beforePorts, afterPorts),
		SubjectsAdded: difference(b, a), SubjectsRemoved: difference(a, b)}
	mac := hmac.New(sha256.New, []byte(s.reviewInstance))
	fmt.Fprintf(mac, "%d:%s:", s.reviewGeneration, importID)
	if err := json.NewEncoder(mac).Encode(p); err != nil {
		return changePreview{}, routes.Snapshot{}, err
	}
	p.ReviewID = hex.EncodeToString(mac.Sum(nil))
	return p, target, nil
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	mode := r.URL.Query().Get("mode")
	if mode == "" {
		mode = "apply"
	}
	if mode != "apply" && mode != "rollback" {
		writeError(w, http.StatusBadRequest, "mode must be apply or rollback")
		return
	}
	release := s.beginMutation(w, r, nil)
	if release == nil {
		return
	}
	defer release()
	p, _, err := s.preview(mode, s.configurationImportDraftSnapshot())
	release()
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleReviewedChange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var request struct{ Mode, ReviewID string }
	release := s.beginMutation(w, r, &request)
	if release == nil {
		return
	}
	defer release()
	discard := r.URL.Path == "/api/changes/discard"
	if request.ReviewID == "" || (request.Mode != "apply" && (request.Mode != "rollback" || discard)) {
		writeError(w, http.StatusBadRequest, "expected reviewId and a valid change mode")
		return
	}
	draft := s.configurationImportDraftSnapshot()
	p, target, err := s.preview(request.Mode, draft)
	if err != nil || !hmac.Equal([]byte(request.ReviewID), []byte(p.ReviewID)) ||
		(request.Mode == "apply" && p.DesiredRevision == p.AppliedRevision && draft == nil) {
		writeError(w, http.StatusConflict, "the reviewed configuration changed or is no longer pending; open a new preview")
		return
	}
	if discard {
		var restore *routes.Snapshot
		if draft != nil {
			restore = &draft.PreviousDesired
		}
		if err := s.store.Discard(p.DesiredRevision, restore); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.setConfigurationImportDraft(nil)
		s.reviewGeneration++
		if !s.store.Pending() {
			s.clearRoutingChangesPending()
		}
		s.audit("routing.discard", map[string]any{"revision": p.DesiredRevision, "import": draft != nil})
		writeJSON(w, http.StatusOK, map[string]bool{"discarded": true, "pendingApply": s.store.Pending()})
		return
	}
	result := s.publishSnapshot(r.Context(), request.Mode, target, draft, release)
	s.audit("routing."+request.Mode, map[string]any{"revision": target.Revision, "committed": result.Committed})
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) publishSnapshot(ctx context.Context, mode string, target routes.Snapshot, draft *configurationImportDraft, release func()) model.ReconcileResult {
	var candidate *model.AppConfig
	commit := s.persistConfigurationImport
	if draft != nil {
		candidate = &draft.LiveConfig
	}
	if mode == "rollback" {
		commit = s.store.CommitRollback
	}
	previousRevision := s.store.AppliedSnapshot().Revision
	return s.reconciler.SyncSnapshot(ctx, candidate, target, func(snapshot routes.Snapshot) error {
		if err := commit(snapshot); err != nil {
			return err
		}
		if snapshot.Revision != previousRevision {
			s.mu.Lock()
			s.invalidateCertificateSampleLocked()
			s.mu.Unlock()
		}
		s.clearRoutingChangesPending()
		release()
		return nil
	})
}

func (s *Server) handleRetryApplied(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	release := s.beginMutation(w, r, nil)
	if release == nil {
		return
	}
	release()
	writeJSON(w, http.StatusOK, s.reconciler.SyncWithoutPendingRoutingChanges(r.Context()))
}
