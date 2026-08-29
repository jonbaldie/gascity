package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/user"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/convergence"
)

// convergenceRequest is a command sent from the controller socket to the
// event loop for serialized processing.
type convergenceRequest struct {
	Command string            `json:"command"` // create, approve, iterate, stop, retry
	BeadID  string            `json:"bead_id"`
	User    string            `json:"user,omitempty"` // resolved client-side for audit attribution
	Params  map[string]string `json:"params"`         // command-specific parameters
	replyCh chan convergenceReply
}

// convergenceReply is the response from the event loop to a socket command.
type convergenceReply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// initConvergenceHandler creates the convergence handler if a bead store is
// available. Called once during CityRuntime.run() initialization.
func (cr *CityRuntime) initConvergenceHandler() {
	store := cr.cityBeadStore()
	if store == nil {
		return
	}
	adapter := newConvergenceStoreAdapter(store, cr.cfg.FormulaLayers.City)
	emitter := &convergenceEventEmitter{rec: cr.rec}
	cr.convStoreAdapter = adapter
	cr.convHandler = &convergence.Handler{
		Store:   adapter,
		Emitter: emitter,
	}
}

// convergenceTick processes active convergence loops by checking indexed
// beads for closed wisps and calling HandleWispClosed. Called from tick().
// Uses the in-memory active index (O(active) instead of O(all beads)).
func (cr *CityRuntime) convergenceTick(ctx context.Context) {
	if cr.convHandler == nil || cr.convergenceReqCh == nil {
		return
	}
	if cr.convStoreAdapter == nil || cr.convStoreAdapter.activeIndex == nil {
		return
	}

	for _, beadID := range cr.convStoreAdapter.activeBeadIDs() {
		cr.processConvergenceTickBead(ctx, beadID)
	}
}

func (cr *CityRuntime) processConvergenceTickBead(ctx context.Context, beadID string) {
	meta, err := cr.convStoreAdapter.GetMetadata(beadID)
	if err != nil || meta[convergence.FieldState] != convergence.StateActive {
		return
	}
	activeWisp := meta[convergence.FieldActiveWisp]
	if activeWisp == "" {
		return
	}
	wispInfo, err := cr.convStoreAdapter.GetBead(activeWisp)
	if err != nil {
		if errors.Is(err, beads.ErrNotFound) {
			cr.reconcileMissingConvergenceWisp(ctx, beadID)
		}
		return
	}
	if wispInfo.Status != "closed" {
		return
	}
	result, err := cr.convHandler.HandleWispClosed(ctx, beadID, activeWisp)
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: convergence: HandleWispClosed(%s, %s): %v\n", //nolint:errcheck
			cr.logPrefix, beadID, activeWisp, err)
		return
	}
	if result.Action != convergence.ActionSkipped {
		fmt.Fprintf(cr.stdout, "Convergence %s: %s (iteration %d)\n", //nolint:errcheck
			beadID, result.Action, result.Iteration)
	}
}

func (cr *CityRuntime) reconcileMissingConvergenceWisp(ctx context.Context, beadID string) {
	reconciler := &convergence.Reconciler{Handler: cr.convHandler}
	report, err := reconciler.ReconcileBeads(ctx, []string{beadID})
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: convergence: reconcile(%s): %v\n", //nolint:errcheck
			cr.logPrefix, beadID, err)
		return
	}
	if len(report.Details) > 0 && report.Details[0].Error != nil {
		fmt.Fprintf(cr.stderr, "%s: convergence: reconcile(%s): %v\n", //nolint:errcheck
			cr.logPrefix, beadID, report.Details[0].Error)
	}
}

// processConvergenceRequests drains the convergence request channel and
// processes each command serially. Called from the event loop to serialize
// CLI commands with tick-based processing.
func (cr *CityRuntime) processConvergenceRequests(ctx context.Context) {
	if cr.convHandler == nil || cr.convergenceReqCh == nil {
		return
	}
	for {
		select {
		case req := <-cr.convergenceReqCh:
			reply := cr.safeHandleConvergenceRequest(ctx, req)
			req.replyCh <- reply
		default:
			return
		}
	}
}

// safeHandleConvergenceRequest wraps handleConvergenceRequest with panic
// recovery so a panicking handler doesn't leave replyCh unwritten and hang
// the socket handler goroutine.
func (cr *CityRuntime) safeHandleConvergenceRequest(ctx context.Context, req convergenceRequest) (reply convergenceReply) {
	defer func() {
		if r := recover(); r != nil {
			reply = convergenceReply{Error: fmt.Sprintf("internal error (panic): %v", r)}
			fmt.Fprintf(cr.stderr, "%s: convergence: panic handling %q for %s: %v\n", //nolint:errcheck
				cr.logPrefix, req.Command, req.BeadID, r)
		}
	}()
	reply = cr.handleConvergenceRequest(ctx, req)
	if reply.Error != "" {
		fmt.Fprintf(cr.stderr, "%s: convergence: %s %s: %s\n", //nolint:errcheck
			cr.logPrefix, req.Command, req.BeadID, reply.Error)
	}
	return reply
}

// handleConvergenceRequest dispatches a single convergence command.
func (cr *CityRuntime) handleConvergenceRequest(ctx context.Context, req convergenceRequest) convergenceReply {
	if cr.convHandler == nil {
		return convergenceReply{Error: "convergence not available (no bead store)"}
	}

	// Use client-supplied username for audit attribution; fall back to
	// daemon user only if the client didn't provide one.
	username := req.User
	if username == "" {
		username = currentUsername()
	}
	return cr.dispatchConvergenceRequest(ctx, req, username)
}

func (cr *CityRuntime) dispatchConvergenceRequest(ctx context.Context, req convergenceRequest, username string) convergenceReply {
	switch req.Command {
	case "create":
		return cr.handleConvergenceCreate(ctx, req)
	case "approve", "iterate", "stop":
		return cr.handleConvergenceAction(ctx, req, username)
	case "retry":
		return cr.handleConvergenceRetry(ctx, req)
	default:
		return convergenceReply{Error: fmt.Sprintf("unknown convergence command: %q", req.Command)}
	}
}

func (cr *CityRuntime) handleConvergenceAction(ctx context.Context, req convergenceRequest, username string) convergenceReply {
	var result any
	var err error
	switch req.Command {
	case "approve":
		result, err = cr.convHandler.ApproveHandler(ctx, req.BeadID, username, "")
	case "iterate":
		result, err = cr.convHandler.IterateHandler(ctx, req.BeadID, username, "")
	case "stop":
		result, err = cr.convHandler.StopHandler(ctx, req.BeadID, username, "")
	}
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}
	return marshalReply(result)
}

// handleConvergenceCreate processes a create command.
func (cr *CityRuntime) handleConvergenceCreate(ctx context.Context, req convergenceRequest) convergenceReply {
	formula := req.Params["formula"]
	target := req.Params["target"]
	if err := cr.checkConvergenceTarget(target); err != nil {
		return convergenceReply{Error: err.Error()}
	}
	params := convergence.CreateParams{
		Formula:           formula,
		Target:            target,
		MaxIterations:     convergenceMaxIterations(req.Params, 5),
		GateMode:          convergenceGateMode(req.Params["gate_mode"]),
		GateCondition:     req.Params["gate_condition"],
		GateTimeout:       req.Params["gate_timeout"],
		GateTimeoutAction: req.Params["gate_timeout_action"],
		Title:             req.Params["title"],
		Vars:              convergenceVars(req.Params),
		CityPath:          cr.cityPath,
		EvaluatePrompt:    req.Params["evaluate_prompt"],
	}

	result, err := cr.convHandler.CreateHandler(ctx, params)
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}
	return marshalReply(result)
}

func (cr *CityRuntime) checkConvergenceTarget(target string) error {
	maxPerAgent := cr.cfg.Convergence.MaxPerAgentOrDefault()
	if err := convergence.CheckConcurrencyLimits(cr.convHandler.Store, target, maxPerAgent); err != nil {
		return err
	}
	return convergence.CheckNestedConvergence(cr.convHandler.Store, "", target)
}

func convergenceMaxIterations(params map[string]string, fallback int) int {
	if v, ok := convergence.DecodeInt(params["max_iterations"]); ok && v > 0 {
		return v
	}
	return fallback
}

func convergenceGateMode(raw string) string {
	if raw == "" {
		return convergence.GateModeManual
	}
	return raw
}

func convergenceVars(params map[string]string) map[string]string {
	vars := make(map[string]string)
	for k, v := range params {
		if strings.HasPrefix(k, "var.") {
			vars[strings.TrimPrefix(k, "var.")] = v
		}
	}
	return vars
}

// handleConvergenceRetry processes a retry command.
func (cr *CityRuntime) handleConvergenceRetry(ctx context.Context, req convergenceRequest) convergenceReply {
	sourceBeadID := req.BeadID
	meta, err := cr.convHandler.Store.GetMetadata(sourceBeadID)
	if err != nil {
		return convergenceReply{Error: fmt.Sprintf("reading source bead: %v", err)}
	}
	if err := cr.checkConvergenceTarget(meta[convergence.FieldTarget]); err != nil {
		return convergenceReply{Error: err.Error()}
	}
	result, err := cr.convHandler.RetryHandler(ctx, sourceBeadID, convergenceRequestUsername(req), convergenceRetryMaxIterations(req.Params, meta))
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}
	return marshalReply(result)
}

func convergenceRequestUsername(req convergenceRequest) string {
	if req.User != "" {
		return req.User
	}
	return currentUsername()
}

func convergenceRetryMaxIterations(params, meta map[string]string) int {
	if maxIter := convergenceMaxIterations(params, 0); maxIter > 0 {
		return maxIter
	}
	return convergenceMaxIterations(meta, 5)
}

// convergenceStartupReconcile runs convergence bead reconciliation on startup
// and then populates the in-memory active index.
func (cr *CityRuntime) convergenceStartupReconcile(ctx context.Context) {
	if cr.convHandler == nil || cr.convergenceReqCh == nil {
		return
	}
	store := cr.cityBeadStore()
	if store == nil {
		return
	}

	// List() waits for CachingStore prime if not yet live, then serves
	// from memory. No subprocess stampede.
	all, err := store.List(beads.ListQuery{Type: "convergence"})
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: convergence reconcile: listing beads: %v\n", cr.logPrefix, err) //nolint:errcheck
		return
	}

	if err := cr.reconcileStartupConvergence(ctx, convergenceBeadIDs(all)); err != nil {
		return
	}
	cr.populateConvergenceIndex()
}

func convergenceBeadIDs(all []beads.Bead) []string {
	ids := make([]string, 0, len(all))
	for _, b := range all {
		ids = append(ids, b.ID)
	}
	return ids
}

func (cr *CityRuntime) reconcileStartupConvergence(ctx context.Context, beadIDs []string) error {
	if len(beadIDs) == 0 {
		return nil
	}
	reconciler := &convergence.Reconciler{Handler: cr.convHandler}
	report, err := reconciler.ReconcileBeads(ctx, beadIDs)
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: convergence reconciliation: %v\n", cr.logPrefix, err) //nolint:errcheck
		return err
	}
	if report.Recovered > 0 || report.Errors > 0 {
		fmt.Fprintf(cr.stdout, "Convergence recovery: %d scanned, %d recovered, %d errors\n", //nolint:errcheck
			report.Scanned, report.Recovered, report.Errors)
	}
	return nil
}

func (cr *CityRuntime) populateConvergenceIndex() {
	if cr.convStoreAdapter == nil {
		return
	}
	if err := cr.convStoreAdapter.populateIndex(); err != nil {
		fmt.Fprintf(cr.stderr, "%s: convergence: populating active index: %v\n", cr.logPrefix, err) //nolint:errcheck
	}
}

// sendConvergenceRequest sends a request through the controller socket and
// waits for a reply. Used by CLI commands.
func sendConvergenceRequest(cityPath string, req convergenceRequest) (convergenceReply, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return convergenceReply{}, fmt.Errorf("marshaling request: %w", err)
	}
	respBytes, err := sendControllerCommand(cityPath, "converge:"+string(data))
	if err != nil {
		return convergenceReply{}, err
	}
	var reply convergenceReply
	if err := json.Unmarshal(respBytes, &reply); err != nil {
		return convergenceReply{}, fmt.Errorf("parsing response: %w", err)
	}
	return reply, nil
}

func marshalReply(v any) convergenceReply {
	data, err := json.Marshal(v)
	if err != nil {
		return convergenceReply{Error: fmt.Sprintf("marshaling result: %v", err)}
	}
	return convergenceReply{Result: data}
}

func currentUsername() string {
	u, err := user.Current()
	if err != nil {
		return "unknown"
	}
	return u.Username
}
