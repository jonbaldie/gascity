package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// sessionResponse is the JSON representation of a chat session.
type sessionResponse struct {
	sessionResponseIdentity
	sessionResponseClassification
	sessionResponseRuntime
	sessionResponseMetadata
}

type sessionResponseIdentity struct {
	ID          string `json:"id"`
	Kind        string `json:"kind,omitempty"`
	Template    string `json:"template"`
	State       string `json:"state"`
	Reason      string `json:"reason,omitempty"`
	Title       string `json:"title"`
	Alias       string `json:"alias,omitempty"`
	Provider    string `json:"provider"`
	DisplayName string `json:"display_name,omitempty"`
	SessionName string `json:"session_name"`
	CreatedAt   string `json:"created_at"`
	LastActive  string `json:"last_active,omitempty"`
	Attached    bool   `json:"attached"`
}

// sessionResponseClassification contains fields derived from config for
// dashboard grouping.
type sessionResponseClassification struct {
	Rig  string `json:"rig,omitempty"`
	Pool string `json:"pool,omitempty"`
}

// sessionResponseRuntime contains fields discovered from the live worker.
type sessionResponseRuntime struct {
	Running       bool   `json:"running"`
	ActiveBead    string `json:"active_bead,omitempty"`
	LastOutput    string `json:"last_output,omitempty"`
	Model         string `json:"model,omitempty"`
	ContextPct    *int   `json:"context_pct,omitempty"`
	ContextWindow *int   `json:"context_window,omitempty"`

	// Activity indicates session turn state: "idle", "in-turn", or omitted.
	Activity string `json:"activity,omitempty"`
}

// sessionResponseMetadata contains capability and bead metadata exposed by
// the API.
type sessionResponseMetadata struct {
	// SubmissionCapabilities describes which semantic submit intents the
	// session runtime can honor.
	SubmissionCapabilities session.SubmissionCapabilities `json:"submission_capabilities,omitempty"`

	// ConfiguredNamedSession marks canonical singleton sessions materialized from
	// [[named_session]] configuration.
	ConfiguredNamedSession bool `json:"configured_named_session,omitempty"`

	// Options contains the effective per-session option overrides from
	// template_overrides bead metadata (e.g., {"permission_mode":"unrestricted"}).
	Options map[string]string `json:"options,omitempty"`

	// Metadata exposes mc_-prefixed bead metadata for external consumers.
	Metadata map[string]string `json:"metadata,omitempty"`
}

type sessionResponseHandle interface {
	worker.StateHandle
	worker.PeekHandle
}

func (s *Server) runtimeSessionResponseHandle(info session.Info) sessionResponseHandle {
	if info.State != session.StateActive {
		return nil
	}
	return newProviderSessionResponseHandle(s.state.SessionProvider(), info.SessionName, info.Provider)
}

func sessionToResponse(info session.Info, cfg *config.City) sessionResponse {
	provider, displayName := info.Provider, ""
	if cfg != nil {
		provider, displayName = resolveProviderInfo(info.Provider, cfg)
	}
	rig, _ := config.ParseQualifiedName(info.Template)
	r := sessionResponse{
		sessionResponseIdentity: sessionResponseIdentity{
			ID:          info.ID,
			Template:    info.Template,
			State:       string(info.State),
			Title:       info.Title,
			Alias:       info.Alias,
			Provider:    provider,
			DisplayName: displayName,
			SessionName: info.SessionName,
			CreatedAt:   info.CreatedAt.Format(time.RFC3339),
			Attached:    info.Attached,
		},
		sessionResponseClassification: sessionResponseClassification{Rig: rig},
		sessionResponseRuntime:        sessionResponseRuntime{},
		sessionResponseMetadata:       sessionResponseMetadata{},
	}
	// Populate pool from config lookup. The pool field is the agent's
	// base name (e.g., "polecat"), useful for dashboard type classification.
	if cfg != nil {
		if agent, ok := findAgent(cfg, info.Template); ok && isMultiSessionAgent(agent) {
			r.Pool = agent.Name
		}
	}
	if !info.LastActive.IsZero() {
		r.LastActive = info.LastActive.Format(time.RFC3339)
	}
	return r
}

// sessionResponseWithReason builds a session response that includes the
// reason field derived from bead metadata. If the bead is nil (not found
// in the index), the reason is omitted.
func sessionResponseWithReason(info session.Info, b *beads.Bead, cfg *config.City, hasDeferredQueue bool) sessionResponse {
	r := sessionToResponse(info, cfg)
	r.Options = sessionResponseOptions(info, b, cfg)
	if b == nil || info.Closed {
		return r
	}
	populateSessionResponseMetadata(&r, b, hasDeferredQueue)
	return r
}

func sessionResponseOptions(info session.Info, b *beads.Bead, cfg *config.City) map[string]string {
	if b == nil || cfg == nil {
		return nil
	}
	rp, _ := resolveProviderForTemplate(info.Template, cfg)
	if rp == nil || len(rp.EffectiveDefaults) == 0 {
		return nil
	}
	merged := make(map[string]string, len(rp.EffectiveDefaults))
	for k, v := range rp.EffectiveDefaults {
		merged[k] = v
	}
	if raw := b.Metadata["template_overrides"]; raw != "" {
		mergeSessionTemplateOverrides(merged, raw)
	}
	return merged
}

func mergeSessionTemplateOverrides(merged map[string]string, raw string) {
	var overrides map[string]string
	if err := json.Unmarshal([]byte(raw), &overrides); err != nil {
		return
	}
	for k, v := range overrides {
		if k != "initial_message" {
			merged[k] = v
		}
	}
}

func populateSessionResponseMetadata(resp *sessionResponse, b *beads.Bead, hasDeferredQueue bool) {
	if k := b.Metadata["mc_session_kind"]; k != "" {
		resp.Kind = k
	}
	resp.Reason = session.LifecycleDisplayReason(b.Status, b.Metadata, time.Now().UTC())
	resp.ConfiguredNamedSession = strings.TrimSpace(b.Metadata[apiNamedSessionMetadataKey]) == "true"
	resp.SubmissionCapabilities = session.SubmissionCapabilitiesForMetadata(b.Metadata, hasDeferredQueue)
	resp.Metadata = filterMetadata(b.Metadata)
}

// filterMetadataAllowedKeys lists non-mc_ metadata keys that are safe to expose.
var filterMetadataAllowedKeys = map[string]bool{
	"template_overrides": true,
}

// filterMetadata returns only metadata keys with the "mc_" prefix plus
// explicitly allowlisted keys. This prevents leaking internal bead fields
// (session_key, command, work_dir, quarantine state) to API consumers.
func filterMetadata(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	filtered := make(map[string]string)
	for k, v := range m {
		if strings.HasPrefix(k, "mc_") || filterMetadataAllowedKeys[k] {
			filtered[k] = v
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// writeResolveError maps session.ResolveSessionID errors to HTTP responses.
func writeResolveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, session.ErrAmbiguous), errors.Is(err, errConfiguredNamedSessionConflict):
		writeError(w, http.StatusConflict, "ambiguous", err.Error())
	case errors.Is(err, session.ErrSessionNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

func (s *Server) handleSessionList(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}
	catalog, err := s.workerSessionCatalog(store)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	cfg := s.state.Config()

	q := r.URL.Query()
	stateFilter := q.Get("state")
	templateFilter := q.Get("template")
	wantPeek := q.Get("peek") == "true"

	all, err := listSessionBeadsForReadModel(store)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	listResult := catalog.ListFullFromBeads(all, stateFilter, templateFilter)
	sessions := listResult.Sessions

	// Build bead index for reason enrichment.
	beadIndex := make(map[string]*beads.Bead)
	for i := range listResult.Beads {
		beadIndex[listResult.Beads[i].ID] = &listResult.Beads[i]
	}

	items := make([]sessionResponse, len(sessions))
	hasDeferredQueue := strings.TrimSpace(s.state.CityPath()) != ""
	for i, sess := range sessions {
		items[i] = sessionResponseWithReason(sess, beadIndex[sess.ID], cfg, hasDeferredQueue)
		s.enrichSessionResponse(&items[i], sess, cfg, s.runtimeSessionResponseHandle(sess), wantPeek, false, false)
	}

	pp := parsePagination(r, maxPaginationLimit)
	if !pp.IsPaging {
		if pp.Limit < len(items) {
			items = items[:pp.Limit]
		}
		writeJSON(w, http.StatusOK, listResponse{Items: items, Total: len(items)})
		return
	}
	page, total, nextCursor := paginate(items, pp)
	if page == nil {
		page = []sessionResponse{}
	}
	writeJSON(w, http.StatusOK, listResponse{Items: page, Total: total, NextCursor: nextCursor})
}

func (s *Server) handleSessionGet(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}
	catalog, err := s.workerSessionCatalog(store)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	cfg := s.state.Config()

	id, err := s.resolveSessionIDAllowClosedWithConfig(store, r.PathValue("id"))
	if err != nil {
		writeResolveError(w, err)
		return
	}
	info, err := catalog.Get(id)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	b, _ := store.Get(id)
	wantPeek := r.URL.Query().Get("peek") == "true"
	resp := sessionResponseWithReason(info, &b, cfg, strings.TrimSpace(s.state.CityPath()) != "")
	handle, err := s.workerHandleForSession(store, id)
	if err == nil {
		s.enrichSessionResponse(&resp, info, cfg, handle, wantPeek, true, true)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSessionSuspend(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}

	id, err := s.resolveSessionIDMaterializingNamedWithContext(r.Context(), store, r.PathValue("id"))
	if err != nil {
		writeResolveError(w, err)
		return
	}
	handle, err := s.workerHandleForSession(store, id)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	if err := handle.Stop(r.Context()); err != nil {
		writeSessionManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleSessionClose(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}
	id, err := s.resolveSessionIDWithConfig(store, r.PathValue("id"))
	if err != nil {
		writeResolveError(w, err)
		return
	}
	handle, err := s.workerHandleForSession(store, id)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	nudgeIDs, err := session.WaitNudgeIDs(store, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if err := handle.Close(r.Context()); err != nil {
		writeSessionManagerError(w, err)
		return
	}
	if err := withdrawQueuedWaitNudges(store, s.state.CityPath(), nudgeIDs); err != nil {
		log.Printf("gc api: withdrawing queued wait nudges after close %s: %v", id, err)
	}

	// Optional: permanently delete the bead after closing.
	if r.URL.Query().Get("delete") == "true" {
		if err := store.Delete(id); err != nil {
			log.Printf("gc api: deleting bead after close %s: %v", id, err)
			writeError(w, http.StatusInternalServerError, "internal", "closed but delete failed: "+err.Error())
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleSessionWake clears hold and quarantine on a session.
func (s *Server) handleSessionWake(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}

	id, err := s.resolveSessionIDMaterializingNamedWithContext(r.Context(), store, r.PathValue("id"))
	if err != nil {
		writeResolveError(w, err)
		return
	}

	b, err := store.Get(id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !session.IsSessionBeadOrRepairable(b) {
		writeError(w, http.StatusBadRequest, "invalid", id+" is not a session")
		return
	}
	session.RepairEmptyType(store, &b)
	nudgeIDs, err := session.WakeSession(store, b, time.Now().UTC())
	if err != nil {
		if state, conflict := session.WakeConflictState(err); conflict {
			writeError(w, http.StatusConflict, "conflict", "session "+id+" is "+state)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if err := withdrawQueuedWaitNudges(store, s.state.CityPath(), nudgeIDs); err != nil {
		log.Printf("gc api: withdrawing queued wait nudges after wake %s: %v", id, err)
	}
	// Clear in-memory crash tracker so the reconciler doesn't immediately
	// re-quarantine the session based on stale crash history.
	sessionName := b.Metadata["session_name"]
	if sessionName != "" {
		s.state.ClearCrashHistory(sessionName)
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "id": id})
}

// handleSessionRename updates a session's title.
func (s *Server) handleSessionRename(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}

	id, err := s.resolveSessionIDWithConfig(store, r.PathValue("id"))
	if err != nil {
		writeResolveError(w, err)
		return
	}

	title, ok := decodeSessionRenameTitle(w, r)
	if !ok {
		return
	}
	if !s.renameSession(w, r, store, id, title) {
		return
	}

	// Re-fetch to return the updated session, consistent with PATCH.
	catalog, err := s.workerSessionCatalog(store)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	info, err := catalog.Get(id)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	updated, _ := store.Get(id)
	rresp := sessionResponseWithReason(info, &updated, s.state.Config(), strings.TrimSpace(s.state.CityPath()) != "")
	writeJSON(w, http.StatusOK, rresp)
}

func decodeSessionRenameTitle(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Title string `json:"title"`
	}
	if decErr := decodeBody(r, &body); decErr != nil {
		writeError(w, http.StatusBadRequest, "invalid", decErr.Error())
		return "", false
	}
	if body.Title == "" {
		writeError(w, http.StatusBadRequest, "invalid", "title is required")
		return "", false
	}
	return body.Title, true
}

func (s *Server) renameSession(w http.ResponseWriter, r *http.Request, store beads.Store, id, title string) bool {
	b, err := store.Get(id)
	if err != nil {
		writeStoreError(w, err)
		return false
	}
	if !session.IsSessionBeadOrRepairable(b) {
		writeError(w, http.StatusBadRequest, "invalid", id+" is not a session")
		return false
	}
	session.RepairEmptyType(store, &b)
	handle, err := s.workerHandleForSession(store, id)
	if err != nil {
		writeSessionManagerError(w, err)
		return false
	}
	if err := handle.Rename(r.Context(), title); err != nil {
		writeSessionManagerError(w, err)
		return false
	}
	return true
}

// enrichSessionResponse populates runtime fields on a session response:
// running state, active bead, peek output, and model/context metadata.
func (s *Server) enrichSessionResponse(resp *sessionResponse, info session.Info, cfg *config.City, runtimeHandle any, wantPeek, liveActiveBead, allowWorkdirTranscriptDiscovery bool) {
	if info.State != session.StateActive {
		return
	}
	stateHandle, peekHandle := s.sessionResponseHandles(info, runtimeHandle)
	if stateHandle == nil {
		return
	}
	state, err := stateHandle.State(context.Background())
	if err != nil {
		return
	}
	resp.Running = workerPhaseHasLiveOutput(state.Phase)

	populateSessionResponseActiveBead(s, resp, info, liveActiveBead)
	populateSessionResponsePeek(resp, peekHandle, wantPeek)
	populateSessionResponseTranscript(s, resp, info, cfg, allowWorkdirTranscriptDiscovery)
}

func (s *Server) sessionResponseHandles(info session.Info, runtimeHandle any) (worker.StateHandle, worker.PeekHandle) {
	switch v := runtimeHandle.(type) {
	case worker.Handle:
		return v, v
	case sessionResponseHandle:
		return v, v
	case runtime.Provider:
		store := s.state.CityBeadStore()
		if store == nil {
			return nil, nil
		}
		resolved, err := s.workerHandleForSession(store, info.ID)
		if err != nil {
			return nil, nil
		}
		return resolved, resolved
	default:
		return nil, nil
	}
}

func populateSessionResponseActiveBead(s *Server, resp *sessionResponse, info session.Info, liveActiveBead bool) {
	if liveActiveBead {
		resp.ActiveBead = s.findLiveActiveBeadForAssignees("", info.ID, info.SessionName, info.Alias, info.Template)
		return
	}
	resp.ActiveBead = s.findActiveBeadForAssignees("", info.ID, info.SessionName, info.Alias, info.Template)
}

func populateSessionResponsePeek(resp *sessionResponse, peekHandle worker.PeekHandle, wantPeek bool) {
	if !wantPeek || !resp.Running || peekHandle == nil {
		return
	}
	if output, err := peekHandle.Peek(context.Background(), 5); err == nil {
		resp.LastOutput = output
	}
}

func populateSessionResponseTranscript(s *Server, resp *sessionResponse, info session.Info, cfg *config.City, allowWorkdirTranscriptDiscovery bool) {
	if !resp.Running || info.WorkDir == "" {
		return
	}
	workDir, provider, ok := sessionResponseTranscriptInputs(info, cfg, allowWorkdirTranscriptDiscovery)
	if !ok {
		return
	}
	factory, err := s.workerFactory(s.state.CityBeadStore())
	if err != nil {
		return
	}
	sessionFile := factory.DiscoverTranscript(provider, workDir, info.SessionKey)
	if sessionFile == "" {
		return
	}
	meta, err := factory.TailMeta(sessionFile)
	if err != nil || meta == nil {
		return
	}
	resp.Model = meta.Model
	if meta.ContextUsage != nil {
		resp.ContextPct = &meta.ContextUsage.Percentage
		resp.ContextWindow = &meta.ContextUsage.ContextWindow
	}
	resp.Activity = meta.Activity
}

func sessionResponseTranscriptInputs(info session.Info, cfg *config.City, allowWorkdirTranscriptDiscovery bool) (string, string, bool) {
	workDir := info.WorkDir
	if abs, err := filepath.Abs(workDir); err == nil {
		workDir = abs
	}
	provider := info.Provider
	if strings.TrimSpace(provider) == "" && cfg != nil {
		provider, _ = resolveProviderInfo(provider, cfg)
	}
	if !allowWorkdirTranscriptDiscovery && !canUseCheapTranscriptLookup(provider, info.SessionKey) {
		return "", "", false
	}
	return workDir, provider, true
}

func canUseCheapTranscriptLookup(provider, sessionKey string) bool {
	if strings.TrimSpace(sessionKey) == "" {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(provider))
	if strings.Contains(p, "codex") || strings.Contains(p, "gemini") {
		return false
	}
	return true
}

// handleSessionPatch handles PATCH /v0/session/{id}. Title and alias are mutable.
func (s *Server) handleSessionPatch(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}

	id, err := s.resolveSessionIDWithConfig(store, r.PathValue("id"))
	if err != nil {
		writeResolveError(w, err)
		return
	}

	titlePtr, aliasPtr, ok := decodeSessionPatch(w, r)
	if !ok {
		return
	}

	if !s.completeSessionPatch(w, store, id, titlePtr, aliasPtr) {
		return
	}
}

func decodeSessionPatch(w http.ResponseWriter, r *http.Request) (*string, *string, bool) {
	var body map[string]any
	if decErr := decodeBody(r, &body); decErr != nil {
		writeError(w, http.StatusBadRequest, "invalid", decErr.Error())
		return nil, nil, false
	}
	if !validateSessionPatchFields(w, body) {
		return nil, nil, false
	}
	titlePtr, aliasPtr, valid := sessionPatchValues(w, body)
	return titlePtr, aliasPtr, valid
}

func validateSessionPatchFields(w http.ResponseWriter, body map[string]any) bool {
	for key := range body {
		if key != "title" && key != "alias" {
			writeError(w, http.StatusForbidden, "forbidden",
				fmt.Sprintf("field %q is immutable on sessions; only 'title' and 'alias' can be patched", key))
			return false
		}
	}
	return true
}

func sessionPatchValues(w http.ResponseWriter, body map[string]any) (*string, *string, bool) {
	var titlePtr *string
	if rawTitle, ok := body["title"]; ok {
		title, isString := rawTitle.(string)
		if !isString || title == "" {
			writeError(w, http.StatusBadRequest, "invalid", "title must be a non-empty string")
			return nil, nil, false
		}
		titlePtr = &title
	}

	var aliasPtr *string
	if rawAlias, ok := body["alias"]; ok {
		alias, isString := rawAlias.(string)
		if !isString {
			writeError(w, http.StatusBadRequest, "invalid", "alias must be a string")
			return nil, nil, false
		}
		aliasPtr = &alias
	}
	if titlePtr == nil && aliasPtr == nil {
		writeError(w, http.StatusBadRequest, "invalid", "at least one of 'title' or 'alias' is required")
		return nil, nil, false
	}
	return titlePtr, aliasPtr, true
}

func (s *Server) applySessionPatch(w http.ResponseWriter, store beads.Store, catalog *worker.SessionCatalog, b beads.Bead, id string, titlePtr, aliasPtr *string) bool {
	updateFn := func() error {
		return catalog.UpdatePresentation(id, titlePtr, aliasPtr)
	}
	if aliasPtr == nil {
		if err := updateFn(); err != nil {
			writeSessionManagerError(w, err)
			return false
		}
		return true
	}
	if strings.TrimSpace(b.Metadata["agent_name"]) != "" {
		writeError(w, http.StatusForbidden, "forbidden", "alias is controller-managed for this session")
		return false
	}
	if err := session.WithCitySessionAliasLock(s.state.CityPath(), *aliasPtr, func() error {
		if err := session.EnsureAliasAvailableWithConfig(store, s.state.Config(), *aliasPtr, id); err != nil {
			return err
		}
		return updateFn()
	}); err != nil {
		writeSessionManagerError(w, err)
		return false
	}
	return true
}

func (s *Server) completeSessionPatch(w http.ResponseWriter, store beads.Store, id string, titlePtr, aliasPtr *string) bool {
	b, ok := loadPatchSession(w, store, id)
	if !ok {
		return false
	}
	catalog, err := s.workerSessionCatalog(store)
	if err != nil {
		writeSessionManagerError(w, err)
		return false
	}
	if !s.applySessionPatch(w, store, catalog, b, id, titlePtr, aliasPtr) {
		return false
	}
	return s.writePatchedSessionResponse(w, store, catalog, id)
}

func loadPatchSession(w http.ResponseWriter, store beads.Store, id string) (beads.Bead, bool) {
	b, err := store.Get(id)
	if err != nil {
		writeStoreError(w, err)
		return beads.Bead{}, false
	}
	if !session.IsSessionBeadOrRepairable(b) {
		writeError(w, http.StatusBadRequest, "invalid", id+" is not a session")
		return beads.Bead{}, false
	}
	session.RepairEmptyType(store, &b)
	return b, true
}

func (s *Server) writePatchedSessionResponse(w http.ResponseWriter, store beads.Store, catalog *worker.SessionCatalog, id string) bool {
	info, err := catalog.Get(id)
	if err != nil {
		writeSessionManagerError(w, err)
		return false
	}
	updated, _ := store.Get(id)
	presp := sessionResponseWithReason(info, &updated, s.state.Config(), strings.TrimSpace(s.state.CityPath()) != "")
	writeJSON(w, http.StatusOK, presp)
	return true
}

// resolveProviderForTemplate resolves the provider for an agent template,
// returning the full ResolvedProvider with EffectiveDefaults and OptionsSchema.
func resolveProviderForTemplate(template string, cfg *config.City) (*config.ResolvedProvider, error) {
	if cfg == nil {
		return nil, fmt.Errorf("no config")
	}
	agent, ok := findAgent(cfg, template)
	if !ok {
		return nil, fmt.Errorf("agent %q not found", template)
	}
	return config.ResolveProvider(&agent, &cfg.Workspace, cfg.Providers, exec.LookPath)
}
