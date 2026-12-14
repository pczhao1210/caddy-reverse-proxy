package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/aidockerfarm/gateway/internal/model"
)

func (s *Server) writeDraft(w http.ResponseWriter, status int, event string, fields map[string]any, key string, value any) {
	s.reviewGeneration++
	s.audit(event, fields)
	writeJSON(w, status, map[string]any{key: value, "pendingApply": true})
}

func (s *Server) rejectManagementPort(w http.ResponseWriter, port int) bool {
	if !s.configSnapshot().ManagementPort(port) {
		return false
	}
	writeError(w, http.StatusBadRequest, fmt.Sprintf("listener port %d is reserved for gateway management", port))
	return true
}

func (s *Server) handleListeners(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"listeners": s.store.Listeners()})
	case http.MethodPost:
		var listener model.Listener
		release := s.beginMutation(w, r, &listener)
		if release == nil {
			return
		}
		defer release()
		if s.rejectManagementPort(w, listener.Port) {
			return
		}
		created, err := s.store.AddListener(listener)
		if err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusCreated, "listener.create", map[string]any{"listenerId": created.ID, "hostname": created.Hostname, "port": created.Port, "protocol": created.Protocol}, "listener", created)
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleListenerByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/listeners/")
	if id == "" {
		writeError(w, http.StatusBadRequest, "listener id is required")
		return
	}
	switch r.Method {
	case http.MethodPut:
		var listener model.Listener
		release := s.beginMutation(w, r, &listener)
		if release == nil {
			return
		}
		defer release()
		if s.rejectManagementPort(w, listener.Port) {
			return
		}
		listener.ID = id
		updated, err := s.store.ReplaceListener(listener)
		if err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusOK, "listener.update", map[string]any{"listenerId": updated.ID, "hostname": updated.Hostname, "port": updated.Port, "protocol": updated.Protocol}, "listener", updated)
	case http.MethodDelete:
		release := s.beginMutation(w, r, nil)
		if release == nil {
			return
		}
		defer release()
		if err := s.store.DeleteListener(id); err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusOK, "listener.delete", map[string]any{"listenerId": id}, "deleted", id)
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleBackendPools(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"backendPools": s.store.BackendPools()})
	case http.MethodPost:
		var pool model.BackendPool
		release := s.beginMutation(w, r, &pool)
		if release == nil {
			return
		}
		defer release()
		created, err := s.store.AddBackendPool(pool)
		if err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusCreated, "backend-pool.create", map[string]any{"backendPoolId": created.ID, "name": created.Name, "targets": len(created.Targets)}, "backendPool", created)
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleBackendPoolByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/backend-pools/")
	if id == "" {
		writeError(w, http.StatusBadRequest, "backend pool id is required")
		return
	}
	switch r.Method {
	case http.MethodPut:
		var pool model.BackendPool
		release := s.beginMutation(w, r, &pool)
		if release == nil {
			return
		}
		defer release()
		pool.ID = id
		updated, err := s.store.ReplaceBackendPool(pool)
		if err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusOK, "backend-pool.update", map[string]any{"backendPoolId": updated.ID, "name": updated.Name, "targets": len(updated.Targets)}, "backendPool", updated)
	case http.MethodDelete:
		release := s.beginMutation(w, r, nil)
		if release == nil {
			return
		}
		defer release()
		if err := s.store.DeleteBackendPool(id); err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusOK, "backend-pool.delete", map[string]any{"backendPoolId": id}, "deleted", id)
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleRoutingRules(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"routingRules": s.store.RoutingRules()})
	case http.MethodPost:
		var rule model.RoutingRule
		release := s.beginMutation(w, r, &rule)
		if release == nil {
			return
		}
		defer release()
		created, err := s.store.AddRoutingRule(rule)
		if err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusCreated, "routing-rule.create", map[string]any{"routingRuleId": created.ID, "listenerId": created.ListenerID, "backendPoolId": created.BackendPoolID}, "routingRule", created)
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleRoutingRuleByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/routing-rules/")
	if id == "" {
		writeError(w, http.StatusBadRequest, "routing rule id is required")
		return
	}
	switch r.Method {
	case http.MethodPut:
		var rule model.RoutingRule
		release := s.beginMutation(w, r, &rule)
		if release == nil {
			return
		}
		defer release()
		rule.ID = id
		updated, err := s.store.ReplaceRoutingRule(rule)
		if err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusOK, "routing-rule.update", map[string]any{"routingRuleId": updated.ID, "listenerId": updated.ListenerID, "backendPoolId": updated.BackendPoolID}, "routingRule", updated)
	case http.MethodDelete:
		release := s.beginMutation(w, r, nil)
		if release == nil {
			return
		}
		defer release()
		if err := s.store.DeleteRoutingRule(id); err != nil {
			writeRoutingResourceError(w, err)
			return
		}
		s.writeDraft(w, http.StatusOK, "routing-rule.delete", map[string]any{"routingRuleId": id}, "deleted", id)
	default:
		methodNotAllowed(w)
	}
}

func writeRoutingResourceError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	message := err.Error()
	if strings.Contains(message, "is used by") || strings.Contains(message, "already exists") {
		status = http.StatusConflict
	} else if strings.Contains(message, "not found") {
		status = http.StatusNotFound
	}
	writeError(w, status, message)
}
