package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/spf13/cobra"
)

const (
	waitBeadType  = sessionpkg.WaitBeadType
	waitBeadLabel = sessionpkg.WaitBeadLabel

	waitStatePending  = "pending"
	waitStateReady    = "ready"
	waitStateClosed   = "closed"
	waitStateCanceled = "canceled"
	waitStateExpired  = "expired"
	waitStateFailed   = "failed"
)

func newWaitCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "wait",
		Short: "Inspect and manage durable session waits",
	}
	cmd.AddCommand(
		newWaitListCmd(stdout, stderr),
		newWaitInspectCmd(stdout, stderr),
		newWaitCancelCmd(stdout, stderr),
		newWaitReadyCmd(stdout, stderr),
	)
	return cmd
}

func newSessionWaitCmd(stdout, stderr io.Writer) *cobra.Command {
	var depIDs []string
	var matchAny bool
	var note string
	var sleep bool
	cmd := &cobra.Command{
		Use:   "wait [session-id-or-alias]",
		Short: "Register a dependency wait for a session",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdSessionWait(args, depIDs, matchAny, note, sleep, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&depIDs, "on-beads", nil, "bead IDs to watch")
	cmd.Flags().BoolVar(&matchAny, "any", false, "wake when any watched bead closes (default: all)")
	cmd.Flags().StringVar(&note, "note", "", "reminder text delivered when the wait is satisfied")
	cmd.Flags().BoolVar(&sleep, "sleep", false, "set wait hold so the session can drain to sleep")
	return cmd
}

func newWaitListCmd(stdout, stderr io.Writer) *cobra.Command {
	var stateFilter string
	var sessionFilter string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List durable waits",
		RunE: func(_ *cobra.Command, _ []string) error {
			if cmdWaitList(stateFilter, sessionFilter, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&stateFilter, "state", "", "filter by wait state")
	cmd.Flags().StringVar(&sessionFilter, "session", "", "filter by session ID")
	return cmd
}

func newWaitInspectCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "inspect <wait-id>",
		Short: "Show details for a wait",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdWaitInspect(args[0], stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newWaitCancelCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <wait-id>",
		Short: "Cancel a wait",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdWaitSetState(args[0], waitStateCanceled, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newWaitReadyCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "ready <wait-id>",
		Short: "Manually mark a wait ready",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdWaitSetState(args[0], waitStateReady, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func cmdSessionWait(args, depIDs []string, matchAny bool, note string, sleep bool, stdout, stderr io.Writer) int {
	if !validSessionWaitInput(depIDs, note, stderr) {
		return 1
	}
	store, code := openCityStore(stderr, "gc session wait")
	if store == nil {
		return code
	}
	target := sessionWaitTarget(args)
	if target == "" {
		fmt.Fprintln(stderr, "gc session wait: session not specified (pass an ID/name or set $GC_SESSION_ID)") //nolint:errcheck
		return 1
	}
	ctx, code := prepareSessionWaitContext(store, target, sleep, stdout, stderr)
	if code != 0 {
		return code
	}
	if !validateSessionWaitDependencies(ctx.cityPath, store, depIDs, stderr) {
		return 1
	}
	waitBead, err := createSessionWaitBead(ctx, depIDs, matchAny, note)
	if err != nil {
		fmt.Fprintf(stderr, "gc session wait: creating wait: %v\n", err) //nolint:errcheck
		return 1
	}
	return completeSessionWait(ctx, waitBead)
}

func validSessionWaitInput(depIDs []string, note string, stderr io.Writer) bool {
	if len(depIDs) == 0 {
		fmt.Fprintln(stderr, "gc session wait: at least one --on-beads value is required") //nolint:errcheck
		return false
	}
	if strings.TrimSpace(note) == "" {
		fmt.Fprintln(stderr, "gc session wait: --note is required") //nolint:errcheck
		return false
	}
	return true
}

func sessionWaitTarget(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return os.Getenv("GC_SESSION_ID")
}

type sessionWaitContext struct {
	cityPath  string
	store     beads.Store
	sessionID string
	session   beads.Bead
	sleep     bool
	stdout    io.Writer
	stderr    io.Writer
}

func prepareSessionWaitContext(store beads.Store, target string, sleep bool, stdout, stderr io.Writer) (sessionWaitContext, int) {
	if err := waitLifecycleEnabled(); err != nil {
		fmt.Fprintf(stderr, "gc session wait: %v\n", err) //nolint:errcheck
		return sessionWaitContext{}, 1
	}
	if sleep && !sessionWaitControllerReady(stderr) {
		return sessionWaitContext{}, 1
	}
	cityPath, cityErr := resolveCity()
	var cfg *config.City
	if cityErr == nil {
		cfg, _ = loadCityConfig(cityPath, stderr)
	}
	sessionID, err := resolveSessionIDWithConfig(cityPath, cfg, store, target)
	if err != nil {
		fmt.Fprintf(stderr, "gc session wait: %v\n", err) //nolint:errcheck
		return sessionWaitContext{}, 1
	}
	session, err := store.Get(sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "gc session wait: %v\n", err) //nolint:errcheck
		return sessionWaitContext{}, 1
	}
	return sessionWaitContext{
		cityPath:  cityPath,
		store:     store,
		sessionID: sessionID,
		session:   session,
		sleep:     sleep,
		stdout:    stdout,
		stderr:    stderr,
	}, 0
}

func sessionWaitControllerReady(stderr io.Writer) bool {
	cityPath, err := resolveCity()
	if err == nil && cityUsesManagedReconciler(cityPath) {
		return true
	}
	fmt.Fprintln(stderr, "gc session wait: a managed controller must be running when --sleep is used") //nolint:errcheck
	return false
}

func validateSessionWaitDependencies(cityPath string, store beads.Store, depIDs []string, stderr io.Writer) bool {
	for _, depID := range depIDs {
		if _, err := loadWaitDependencyBead(cityPath, store, depID); err != nil {
			fmt.Fprintf(stderr, "gc session wait: dependency %s: %v\n", depID, err) //nolint:errcheck
			return false
		}
	}
	return true
}

func createSessionWaitBead(ctx sessionWaitContext, depIDs []string, matchAny bool, note string) (beads.Bead, error) {
	state := waitStatePending
	now := time.Now().UTC()
	meta := map[string]string{
		"session_id":         ctx.sessionID,
		"session_name":       ctx.session.Metadata["session_name"],
		"kind":               "deps",
		"state":              state,
		"dep_ids":            strings.Join(depIDs, ","),
		"dep_mode":           "all",
		"registered_epoch":   ctx.session.Metadata["continuation_epoch"],
		"delivery_attempt":   "1",
		"created_by_session": os.Getenv("GC_SESSION_ID"),
		"created_at":         now.Format(time.RFC3339),
	}
	if matchAny {
		meta["dep_mode"] = "any"
	}
	waitBead, err := ctx.store.Create(beads.Bead{
		Title:       "wait:" + ctx.session.Title,
		Type:        waitBeadType,
		Description: note,
		Labels: []string{
			waitBeadLabel,
			"session:" + ctx.sessionID,
		},
		Metadata: meta,
	})
	return waitBead, err
}

func completeSessionWait(ctx sessionWaitContext, waitBead beads.Bead) int {
	now := time.Now().UTC()
	ready, depErr := depsWaitReadyDetailedForCity(ctx.cityPath, ctx.store, waitBead)
	if depErr != nil {
		if err := setWaitTerminalState(ctx.store, waitBead.ID, map[string]string{
			"state":      waitStateFailed,
			"failed_at":  now.Format(time.RFC3339),
			"last_error": depErr.Error(),
		}); err != nil {
			fmt.Fprintf(ctx.stderr, "gc session wait: setting failed state: %v\n", err) //nolint:errcheck
		}
		fmt.Fprintf(ctx.stderr, "gc session wait: dependency state check: %v\n", depErr) //nolint:errcheck
		return 1
	}
	if ready {
		if err := ctx.store.SetMetadataBatch(waitBead.ID, map[string]string{
			"state":    waitStateReady,
			"ready_at": now.Format(time.RFC3339),
		}); err != nil {
			fmt.Fprintf(ctx.stderr, "gc session wait: setting ready state: %v\n", err) //nolint:errcheck
			return 1
		}
		fmt.Fprintf(ctx.stdout, "Registered wait %s for session %s (already ready).\n", waitBead.ID, ctx.sessionID) //nolint:errcheck
		return 0
	}
	if ctx.sleep {
		if err := ctx.store.SetMetadataBatch(ctx.sessionID, map[string]string{
			"wait_hold":    "true",
			"sleep_intent": "wait-hold",
		}); err != nil {
			fmt.Fprintf(ctx.stderr, "gc session wait: setting wait hold: %v\n", err) //nolint:errcheck
			return 1
		}
		if cityPath, err := resolveCity(); err == nil {
			if err := pokeController(cityPath); err != nil {
				fmt.Fprintf(ctx.stderr, "gc session wait: poking controller: %v\n", err) //nolint:errcheck
				return 1
			}
		}
		fmt.Fprintf(ctx.stdout, "Registered wait %s for session %s.\nSession %s draining to sleep.\n", waitBead.ID, ctx.sessionID, ctx.sessionID) //nolint:errcheck
		return 0
	}
	fmt.Fprintf(ctx.stdout, "Registered wait %s for session %s.\n", waitBead.ID, ctx.sessionID) //nolint:errcheck
	return 0
}

func cmdWaitList(stateFilter, sessionFilter string, stdout, stderr io.Writer) int {
	store, code := openCityStore(stderr, "gc wait list")
	if store == nil {
		return code
	}
	items, err := loadWaitBeads(store)
	if err != nil {
		fmt.Fprintf(stderr, "gc wait list: %v\n", err) //nolint:errcheck
		return 1
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "WAIT\tSESSION\tSTATE\tKIND\tNOTE") //nolint:errcheck
	for _, item := range items {
		if stateFilter != "" && item.Metadata["state"] != stateFilter {
			continue
		}
		if sessionFilter != "" && item.Metadata["session_id"] != sessionFilter {
			continue
		}
		note := item.Description
		if note == "" {
			note = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", item.ID, item.Metadata["session_id"], item.Metadata["state"], item.Metadata["kind"], note) //nolint:errcheck
	}
	_ = tw.Flush()
	return 0
}

func cmdWaitInspect(waitID string, stdout, stderr io.Writer) int {
	store, code := openCityStore(stderr, "gc wait inspect")
	if store == nil {
		return code
	}
	b, err := store.Get(waitID)
	if err != nil {
		fmt.Fprintf(stderr, "gc wait inspect: %v\n", err) //nolint:errcheck
		return 1
	}
	if !sessionpkg.IsWaitBead(b) {
		fmt.Fprintf(stderr, "gc wait inspect: %s is not a wait\n", waitID) //nolint:errcheck
		return 1
	}
	fmt.Fprintf(stdout, "Wait:       %s\n", b.ID)                                               //nolint:errcheck
	fmt.Fprintf(stdout, "Session:    %s\n", b.Metadata["session_id"])                           //nolint:errcheck
	fmt.Fprintf(stdout, "State:      %s\n", b.Metadata["state"])                                //nolint:errcheck
	fmt.Fprintf(stdout, "Kind:       %s\n", b.Metadata["kind"])                                 //nolint:errcheck
	fmt.Fprintf(stdout, "Deps:       %s (%s)\n", b.Metadata["dep_ids"], b.Metadata["dep_mode"]) //nolint:errcheck
	fmt.Fprintf(stdout, "Epoch:      %s\n", b.Metadata["registered_epoch"])                     //nolint:errcheck
	fmt.Fprintf(stdout, "Attempt:    %s\n", b.Metadata["delivery_attempt"])                     //nolint:errcheck
	fmt.Fprintf(stdout, "Nudge:      %s\n", b.Metadata["nudge_id"])                             //nolint:errcheck
	fmt.Fprintf(stdout, "Note:       %s\n", b.Description)                                      //nolint:errcheck
	return 0
}

func cmdWaitSetState(waitID, state string, stdout, stderr io.Writer) int {
	store, code := openCityStore(stderr, "gc wait")
	if store == nil {
		return code
	}
	b, ok := loadWaitForState(store, waitID, stderr)
	if !ok {
		return 1
	}
	if !validateWaitStateLifecycle(state, stderr) {
		return 1
	}
	return runWaitStateCommand(store, b, waitID, state, stdout, stderr)
}

func runWaitStateCommand(store beads.Store, wait beads.Bead, waitID, state string, stdout, stderr io.Writer) int {
	now := time.Now().UTC().Format(time.RFC3339)
	if state == waitStateReady && wait.Status == "closed" {
		return retryClosedWaitCommand(store, wait, waitID, now, stdout, stderr)
	}
	batch, err := waitStateUpdateBatch(store, wait, state, now)
	if err != nil {
		fmt.Fprintf(stderr, "gc wait: %v\n", err) //nolint:errcheck
		return 1
	}
	if err := applyWaitStateUpdate(store, waitID, state, batch); err != nil {
		fmt.Fprintf(stderr, "gc wait: %v\n", err) //nolint:errcheck
		return 1
	}
	if state == waitStateCanceled {
		if !cleanupCanceledWait(store, wait, stderr) {
			return 1
		}
	}
	fmt.Fprintf(stdout, "Updated wait %s to %s.\n", waitID, state) //nolint:errcheck
	return 0
}

func loadWaitForState(store beads.Store, waitID string, stderr io.Writer) (beads.Bead, bool) {
	b, err := store.Get(waitID)
	if err != nil {
		fmt.Fprintf(stderr, "gc wait: %v\n", err) //nolint:errcheck
		return beads.Bead{}, false
	}
	if !sessionpkg.IsWaitBead(b) {
		fmt.Fprintf(stderr, "gc wait: %s is not a wait\n", waitID) //nolint:errcheck
		return beads.Bead{}, false
	}
	return b, true
}

func validateWaitStateLifecycle(state string, stderr io.Writer) bool {
	if state != waitStateReady {
		return true
	}
	if err := waitLifecycleEnabled(); err != nil {
		fmt.Fprintf(stderr, "gc wait: %v\n", err) //nolint:errcheck
		return false
	}
	return true
}

func retryClosedWaitCommand(store beads.Store, wait beads.Bead, waitID, now string, stdout, stderr io.Writer) int {
	retried, err := retryClosedWait(store, wait, now)
	if err != nil {
		fmt.Fprintf(stderr, "gc wait: %v\n", err) //nolint:errcheck
		return 1
	}
	fmt.Fprintf(stdout, "Retried wait %s as %s.\n", waitID, retried.ID) //nolint:errcheck
	return 0
}

func waitStateUpdateBatch(store beads.Store, wait beads.Bead, state, now string) (map[string]string, error) {
	batch := map[string]string{"state": state}
	switch state {
	case waitStateReady:
		batch["ready_at"] = now
		nextAttempt, err := nextWaitDeliveryAttempt(store, wait)
		if err != nil {
			return nil, err
		}
		if nextAttempt != "" {
			resetWaitDeliveryMetadata(batch, nextAttempt)
		}
	case waitStateCanceled:
		batch["canceled_at"] = now
	}
	return batch, nil
}

func resetWaitDeliveryMetadata(batch map[string]string, nextAttempt string) {
	batch["delivery_attempt"] = nextAttempt
	batch["nudge_id"] = ""
	batch["commit_boundary"] = ""
	batch["last_error"] = ""
	batch["closed_at"] = ""
	batch["failed_at"] = ""
	batch["expired_at"] = ""
	batch["canceled_at"] = ""
}

func applyWaitStateUpdate(store beads.Store, waitID, state string, batch map[string]string) error {
	if state == waitStateCanceled {
		return setWaitTerminalState(store, waitID, batch)
	}
	return store.SetMetadataBatch(waitID, batch)
}

func cleanupCanceledWait(store beads.Store, wait beads.Bead, stderr io.Writer) bool {
	if cityPath, err := resolveCity(); err == nil {
		if err := withdrawQueuedWaitNudges(cityPath, []string{wait.Metadata["nudge_id"]}); err != nil {
			fmt.Fprintf(stderr, "gc wait: withdrawing queued nudge: %v\n", err) //nolint:errcheck
			return false
		}
	}
	if err := clearSessionWaitHoldIfIdle(store, wait.Metadata["session_id"]); err != nil {
		fmt.Fprintf(stderr, "gc wait: clearing session wait hold: %v\n", err) //nolint:errcheck
		return false
	}
	return true
}

func loadWaitBeads(store beads.Store) ([]beads.Bead, error) {
	if store == nil {
		return nil, nil
	}
	return loadWaitBeadsByLabel(store, waitBeadLabel)
}

func loadSessionWaitBeads(store beads.Store, sessionID string) ([]beads.Bead, error) {
	if store == nil || sessionID == "" {
		return nil, nil
	}
	return loadWaitBeadsByLabel(store, "session:"+sessionID)
}

func waitNudgeIDsForSession(store beads.Store, sessionID string) ([]string, error) {
	return sessionpkg.WaitNudgeIDs(store, sessionID)
}

func loadWaitBeadsByLabel(store beads.Store, label string) ([]beads.Bead, error) {
	all, err := store.List(beads.ListQuery{Label: label})
	if err != nil {
		return nil, err
	}
	result := make([]beads.Bead, 0, len(all))
	for _, item := range all {
		if item.Status == "closed" {
			continue
		}
		if !sessionpkg.IsWaitBead(item) {
			continue
		}
		result = append(result, item)
	}
	return result, nil
}

func depsWaitReady(store beads.Store, wait beads.Bead) bool {
	ready, err := depsWaitReadyDetailed(store, wait)
	return err == nil && ready
}

func depsWaitReadyDetailed(store beads.Store, wait beads.Bead) (bool, error) {
	return depsWaitReadyDetailedForCity("", store, wait)
}

func depsWaitReadyDetailedForCity(cityPath string, store beads.Store, wait beads.Bead) (bool, error) {
	depIDs := parseWaitDependencyIDs(wait.Metadata["dep_ids"])
	if len(depIDs) == 0 {
		return false, nil
	}
	return evaluateWaitDependencies(cityPath, store, depIDs, wait.Metadata["dep_mode"])
}

func parseWaitDependencyIDs(raw string) []string {
	rawDepIDs := strings.Split(raw, ",")
	depIDs := make([]string, 0, len(rawDepIDs))
	for _, depID := range rawDepIDs {
		if depID = strings.TrimSpace(depID); depID != "" {
			depIDs = append(depIDs, depID)
		}
	}
	return depIDs
}

type waitDependencyCheck struct {
	found      bool
	closed     bool
	missingErr error
}

func evaluateWaitDependencies(cityPath string, store beads.Store, depIDs []string, mode string) (bool, error) {
	progress := waitDependencyProgress{total: len(depIDs)}
	for _, depID := range depIDs {
		check, err := checkWaitDependency(cityPath, store, depID, mode)
		if err != nil {
			return false, err
		}
		ready, err := progress.add(check, mode)
		if err != nil {
			return false, err
		}
		if ready {
			return true, nil
		}
	}
	return progress.ready(mode)
}

type waitDependencyProgress struct {
	total      int
	closed     int
	found      bool
	missingErr error
}

func (p *waitDependencyProgress) add(check waitDependencyCheck, mode string) (bool, error) {
	if check.missingErr != nil {
		if p.missingErr == nil {
			p.missingErr = check.missingErr
		}
		return false, nil
	}
	p.found = p.found || check.found
	if !check.closed {
		return false, nil
	}
	p.closed++
	return mode == "any", nil
}

func (p waitDependencyProgress) ready(mode string) (bool, error) {
	if mode == "any" {
		if !p.found && p.missingErr != nil {
			return false, p.missingErr
		}
		return false, nil
	}
	return p.closed == p.total, nil
}

func checkWaitDependency(cityPath string, store beads.Store, depID, mode string) (waitDependencyCheck, error) {
	dep, err := loadWaitDependencyBead(cityPath, store, depID)
	if err == nil {
		return waitDependencyCheck{found: true, closed: dep.Status == "closed"}, nil
	}
	if !errors.Is(err, beads.ErrNotFound) || mode != "any" {
		return waitDependencyCheck{}, fmt.Errorf("dependency %s: %w", depID, err)
	}
	return waitDependencyCheck{
		missingErr: fmt.Errorf("dependency %s: %w", depID, err),
	}, nil
}

func loadWaitDependencyBead(cityPath string, cityStore beads.Store, depID string) (beads.Bead, error) {
	if strings.TrimSpace(cityPath) == "" {
		return loadWaitDependencyFromStore(cityStore, depID)
	}
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		return beads.Bead{}, err
	}
	cityRoot := filepath.Clean(cityPath)
	for _, scopeRoot := range convoyStoreCandidates(cfg, cityPath, depID) {
		scopeRoot = resolveStoreScopeRoot(cityPath, scopeRoot)
		dep, found, err := loadWaitDependencyFromScope(cityRoot, cityPath, scopeRoot, cityStore, depID)
		if err != nil {
			return beads.Bead{}, err
		}
		if found {
			return dep, nil
		}
	}
	return beads.Bead{}, beads.ErrNotFound
}

func loadWaitDependencyFromStore(store beads.Store, depID string) (beads.Bead, error) {
	if store == nil {
		return beads.Bead{}, beads.ErrNotFound
	}
	return store.Get(depID)
}

func loadWaitDependencyFromScope(cityRoot, cityPath, scopeRoot string, cityStore beads.Store, depID string) (beads.Bead, bool, error) {
	if scopeRoot == cityRoot && cityStore != nil {
		dep, err := cityStore.Get(depID)
		if errors.Is(err, beads.ErrNotFound) {
			return beads.Bead{}, false, nil
		}
		return dep, err == nil, err
	}
	scopeStore, err := openStoreAtForCity(scopeRoot, cityPath)
	if err != nil {
		return beads.Bead{}, false, nil
	}
	dep, err := scopeStore.Get(depID)
	if errors.Is(err, beads.ErrNotFound) {
		return beads.Bead{}, false, nil
	}
	return dep, err == nil, err
}

func retryableWaitMetadata(src map[string]string) map[string]string {
	if src["kind"] != "deps" {
		meta := make(map[string]string, len(src))
		for key, value := range src {
			if value == "" {
				continue
			}
			meta[key] = value
		}
		return meta
	}
	keys := []string{
		"session_id",
		"session_name",
		"kind",
		"dep_ids",
		"dep_mode",
		"registered_epoch",
		"created_by_session",
		"expires_at",
	}
	meta := make(map[string]string, len(keys)+8)
	for _, key := range keys {
		if value := src[key]; value != "" {
			meta[key] = value
		}
	}
	return meta
}

func prepareWaitWakeState(store beads.Store, now time.Time) (map[string]bool, error) {
	return prepareWaitWakeStateForCity("", store, now)
}

func prepareWaitWakeStateForCity(cityPath string, store beads.Store, now time.Time) (map[string]bool, error) {
	return prepareWaitWakeStateForCityWithSnapshot(cityPath, store, now, nil)
}

func prepareWaitWakeStateForCityWithSnapshot(cityPath string, store beads.Store, now time.Time, sessionBeads *sessionBeadSnapshot) (map[string]bool, error) {
	waits, err := loadWaitBeads(store)
	if err != nil {
		return nil, err
	}
	sessionBeads, err = ensureWaitSessionSnapshot(store, sessionBeads)
	if err != nil {
		return nil, err
	}
	readyWaitSet := make(map[string]bool)
	for _, wait := range waits {
		sessionID, ready, err := processWaitWakeState(cityPath, store, sessionBeads, wait, now)
		if err != nil {
			return nil, err
		}
		if ready {
			readyWaitSet[sessionID] = true
		}
	}
	return readyWaitSet, nil
}

func ensureWaitSessionSnapshot(store beads.Store, snapshot *sessionBeadSnapshot) (*sessionBeadSnapshot, error) {
	if snapshot != nil {
		return snapshot, nil
	}
	return loadSessionBeadSnapshot(store)
}

func processWaitWakeState(cityPath string, store beads.Store, sessions *sessionBeadSnapshot, wait beads.Bead, now time.Time) (string, bool, error) {
	wake, proceed, err := prepareWaitWakeSession(store, sessions, wait, now)
	if err != nil || !proceed || !wake.active {
		return "", false, err
	}
	if wake.state == waitStateReady {
		ready, err := processReadyWaitWake(store, wait, wake.sessionID, now)
		return wake.sessionID, ready, err
	}
	if wait.Metadata["kind"] != "deps" {
		return "", false, nil
	}
	ready, err := processDependencyWaitWake(cityPath, store, wait, wake.sessionID, now)
	return wake.sessionID, ready, err
}

type waitWakeSession struct {
	state     string
	sessionID string
	active    bool
}

func prepareWaitWakeSession(store beads.Store, sessions *sessionBeadSnapshot, wait beads.Bead, now time.Time) (waitWakeSession, bool, error) {
	state, sessionID, ok := waitWakeIdentity(wait)
	if !ok {
		return waitWakeSession{}, false, nil
	}
	session, active, found := resolveWaitSession(sessions, sessionID)
	if !found {
		return waitWakeSession{}, false, nil
	}
	handled, err := cancelStaleWaitIfNeeded(store, wait, sessionID, session, now)
	if err != nil || handled {
		return waitWakeSession{}, false, err
	}
	if !active {
		return waitWakeSession{}, false, nil
	}
	handled, err = expireWaitIfNeeded(store, wait, sessionID, now)
	if err != nil || handled {
		return waitWakeSession{}, false, err
	}
	return waitWakeSession{state: state, sessionID: sessionID, active: true}, true, nil
}

func waitWakeIdentity(wait beads.Bead) (string, string, bool) {
	state := wait.Metadata["state"]
	sessionID := wait.Metadata["session_id"]
	return state, sessionID, sessionID != "" && !isWaitTerminal(state)
}

func resolveWaitSession(sessions *sessionBeadSnapshot, sessionID string) (beads.Bead, bool, bool) {
	if session, ok := sessions.FindByID(sessionID); ok {
		return session, true, true
	}
	if session, ok := sessions.findByIDIncludingClosed(sessionID); ok {
		return session, false, true
	}
	return beads.Bead{}, false, false
}

func cancelStaleWaitIfNeeded(store beads.Store, wait beads.Bead, sessionID string, session beads.Bead, now time.Time) (bool, error) {
	epoch := wait.Metadata["registered_epoch"]
	currentEpoch := session.Metadata["continuation_epoch"]
	if epoch == "" || currentEpoch == "" || epoch == currentEpoch {
		return false, nil
	}
	if err := setWaitTerminalState(store, wait.ID, map[string]string{
		"state":       waitStateCanceled,
		"canceled_at": now.UTC().Format(time.RFC3339),
		"last_error":  "continuation-stale",
	}); err != nil {
		return false, err
	}
	return true, clearSessionWaitHoldIfIdle(store, sessionID)
}

func expireWaitIfNeeded(store beads.Store, wait beads.Bead, sessionID string, now time.Time) (bool, error) {
	expiresAt := wait.Metadata["expires_at"]
	if expiresAt == "" {
		return false, nil
	}
	ts, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil || ts.After(now) {
		return false, nil
	}
	if err := setWaitTerminalState(store, wait.ID, map[string]string{
		"state":      waitStateExpired,
		"expired_at": now.UTC().Format(time.RFC3339),
	}); err != nil {
		return false, err
	}
	return true, clearSessionWaitHoldIfIdle(store, sessionID)
}

func processReadyWaitWake(store beads.Store, wait beads.Bead, sessionID string, now time.Time) (bool, error) {
	done, err := finalizeReadyWaitFromNudge(store, wait, now)
	if err != nil {
		return false, err
	}
	if done {
		return false, clearSessionWaitHoldIfIdle(store, sessionID)
	}
	return true, nil
}

func processDependencyWaitWake(cityPath string, store beads.Store, wait beads.Bead, sessionID string, now time.Time) (bool, error) {
	ready, depErr := depsWaitReadyDetailedForCity(cityPath, store, wait)
	if depErr != nil {
		if !errors.Is(depErr, beads.ErrNotFound) {
			return false, depErr
		}
		if err := setWaitTerminalState(store, wait.ID, map[string]string{
			"state":      waitStateFailed,
			"failed_at":  now.UTC().Format(time.RFC3339),
			"last_error": depErr.Error(),
		}); err != nil {
			return false, err
		}
		return false, clearSessionWaitHoldIfIdle(store, sessionID)
	}
	if !ready {
		return false, nil
	}
	if err := store.SetMetadataBatch(wait.ID, map[string]string{
		"state":    waitStateReady,
		"ready_at": now.UTC().Format(time.RFC3339),
	}); err != nil {
		return false, err
	}
	return true, nil
}

func dispatchReadyWaitNudges(cityPath string, store beads.Store, _ runtime.Provider, now time.Time) error {
	return dispatchReadyWaitNudgesWithSnapshot(cityPath, store, now, nil)
}

func dispatchReadyWaitNudgesWithSnapshot(cityPath string, store beads.Store, now time.Time, sessionBeads *sessionBeadSnapshot) error {
	waits, err := loadWaitBeads(store)
	if err != nil {
		return err
	}
	sessionBeads, err = ensureWaitSessionSnapshot(store, sessionBeads)
	if err != nil {
		return err
	}
	for _, wait := range waits {
		if err := dispatchReadyWaitNudge(cityPath, store, sessionBeads, wait, now); err != nil {
			return err
		}
	}
	return nil
}

func dispatchReadyWaitNudge(cityPath string, store beads.Store, sessions *sessionBeadSnapshot, wait beads.Bead, now time.Time) error {
	if wait.Metadata["state"] != waitStateReady {
		return nil
	}
	sessionID := wait.Metadata["session_id"]
	if sessionID == "" {
		return nil
	}
	sessionBead, ok := sessions.FindByID(sessionID)
	if !ok || !cachedSessionCanReceiveWaitNudge(sessionBead) {
		return nil
	}
	nudgeID := waitNudgeID(wait)
	if nudgeID == "" {
		return nil
	}
	if queuedWaitNudgeExists(store, nudgeID) {
		return nil
	}
	item := buildReadyWaitNudge(wait, sessionBead, sessionID, nudgeID, now)
	return enqueueQueuedWaitNudge(cityPath, store, wait, sessionBead, item)
}

func queuedWaitNudgeExists(store beads.Store, nudgeID string) bool {
	_, ok, err := findQueuedNudgeBead(store, nudgeID)
	return err == nil && ok
}

func buildReadyWaitNudge(wait beads.Bead, session beads.Bead, sessionID, nudgeID string, now time.Time) queuedNudge {
	message := strings.TrimSpace(wait.Description)
	if message == "" {
		message = "Wait satisfied."
	}
	message = fmt.Sprintf("Wait satisfied (%s): %s", wait.ID, message)
	return newQueuedNudgeWithOptions(waitNudgeAgent(session), message, "wait", now, queuedNudgeOptions{
		ID:                nudgeID,
		SessionID:         sessionID,
		ContinuationEpoch: wait.Metadata["registered_epoch"],
		Reference:         &nudgeReference{Kind: "bead", ID: wait.ID},
	})
}

func enqueueQueuedWaitNudge(cityPath string, store beads.Store, wait, session beads.Bead, item queuedNudge) error {
	if err := enqueueQueuedNudgeWithStore(cityPath, store, item); err != nil {
		return err
	}
	if err := store.SetMetadata(wait.ID, "nudge_id", item.ID); err != nil {
		return fmt.Errorf("setting wait nudge_id: %w", err)
	}
	// provider_kind is stamped from ResolvedProvider.Kind /
	// BuiltinAncestor at session-bead creation, so wrapped codex
	// aliases already surface as "codex" here. The provider fallback
	// covers sessions created before provider_kind was stamped.
	if sessionProviderFamily(session) != "codex" {
		return nil
	}
	if err := startNudgePoller.v(cityPath, waitNudgeAgent(session), session.Metadata["session_name"]); err != nil {
		return fmt.Errorf("starting wait nudge poller: %w", err)
	}
	return nil
}

func cachedSessionCanReceiveWaitNudge(sessionBead beads.Bead) bool {
	switch sessionpkg.State(strings.TrimSpace(sessionBead.Metadata["state"])) {
	case "", sessionpkg.StateActive, sessionpkg.StateAwake:
		return true
	default:
		return false
	}
}

func finalizeReadyWaitFromNudge(store beads.Store, wait beads.Bead, now time.Time) (bool, error) {
	nudgeID := wait.Metadata["nudge_id"]
	if nudgeID == "" {
		nudgeID = waitNudgeID(wait)
	}
	if nudgeID == "" {
		return false, nil
	}
	nudge, ok, err := findAnyQueuedNudgeBead(store, nudgeID)
	if err != nil || !ok {
		return false, err
	}
	switch nudge.Metadata["state"] {
	case "injected", "accepted_for_injection":
		return true, setWaitTerminalState(store, wait.ID, map[string]string{
			"state":           waitStateClosed,
			"closed_at":       now.UTC().Format(time.RFC3339),
			"nudge_id":        nudgeID,
			"commit_boundary": nudge.Metadata["commit_boundary"],
		})
	case "expired", "failed":
		return true, setWaitTerminalState(store, wait.ID, map[string]string{
			"state":           waitStateFailed,
			"failed_at":       now.UTC().Format(time.RFC3339),
			"nudge_id":        nudgeID,
			"last_error":      nudge.Metadata["terminal_reason"],
			"commit_boundary": nudge.Metadata["commit_boundary"],
		})
	default:
		return false, nil
	}
}

func cancelWaitsForSession(store beads.Store, sessionID string) error {
	if store == nil || sessionID == "" {
		return nil
	}
	waits, err := loadSessionWaitBeads(store, sessionID)
	if err != nil {
		return err
	}
	nudgeIDs := openWaitNudgeIDs(waits, sessionID)
	if err := sessionpkg.CancelWaits(store, sessionID, time.Now().UTC()); err != nil {
		return err
	}
	return withdrawSessionWaitNudges(nudgeIDs)
}

func openWaitNudgeIDs(waits []beads.Bead, sessionID string) []string {
	nudgeIDs := make([]string, 0, len(waits))
	for _, wait := range waits {
		if wait.Metadata["session_id"] == sessionID && !isWaitTerminal(wait.Metadata["state"]) {
			if nudgeID := wait.Metadata["nudge_id"]; nudgeID != "" {
				nudgeIDs = append(nudgeIDs, nudgeID)
			}
		}
	}
	return nudgeIDs
}

func withdrawSessionWaitNudges(nudgeIDs []string) error {
	cityPath, err := resolveCity()
	if err != nil {
		return nil
	}
	return withdrawQueuedWaitNudges(cityPath, nudgeIDs)
}

func clearSessionWaitHold(store beads.Store, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	batch := map[string]string{
		"wait_hold":    "",
		"sleep_intent": "",
	}
	if store != nil {
		if sessionBead, err := store.Get(sessionID); err == nil && sessionBead.Metadata["sleep_reason"] == "wait-hold" {
			batch["sleep_reason"] = ""
		}
	}
	return store.SetMetadataBatch(sessionID, batch)
}

func clearSessionWaitHoldIfIdle(store beads.Store, sessionID string) error {
	hasWaits, err := hasNonTerminalWaits(store, sessionID)
	if err != nil {
		return err
	}
	if hasWaits {
		return nil
	}
	return clearSessionWaitHold(store, sessionID)
}

func hasNonTerminalWaits(store beads.Store, sessionID string) (bool, error) {
	waits, err := loadWaitBeads(store)
	if err != nil {
		return false, err
	}
	for _, wait := range waits {
		if wait.Metadata["session_id"] != sessionID {
			continue
		}
		if !isWaitTerminal(wait.Metadata["state"]) {
			return true, nil
		}
	}
	return false, nil
}

func isWaitTerminal(state string) bool {
	return sessionpkg.IsWaitTerminalState(state)
}

func waitNudgeID(wait beads.Bead) string {
	attempt := wait.Metadata["delivery_attempt"]
	if attempt == "" {
		attempt = "1"
	}
	epoch := wait.Metadata["registered_epoch"]
	if epoch == "" {
		epoch = "0"
	}
	return "wait-" + strings.ReplaceAll(wait.ID, "/", "-") + "-" + epoch + "-" + attempt
}

func waitNudgeAgent(sessionBead beads.Bead) string {
	if agent := sessionBead.Metadata["agent_name"]; agent != "" {
		return agent
	}
	return sessionBead.Metadata["template"]
}

// sessionProviderFamily returns the built-in provider family for a session
// bead. Preference order matches internal/session.providerKind:
//  1. builtin_ancestor — stamped from ResolvedProvider.BuiltinAncestor
//     at session-bead creation for explicit-base custom providers.
//  2. provider_kind — stamped for command-matched legacy aliases.
//  3. provider — raw provider metadata, last-resort fallback.
//
// Call sites that branch on provider family MUST consume this helper
// instead of reading the provider field directly so wrapped custom
// aliases behave like their built-in ancestor.
func sessionProviderFamily(sessionBead beads.Bead) string {
	if ancestor := strings.TrimSpace(sessionBead.Metadata["builtin_ancestor"]); ancestor != "" {
		return ancestor
	}
	if kind := strings.TrimSpace(sessionBead.Metadata["provider_kind"]); kind != "" {
		return kind
	}
	return strings.TrimSpace(sessionBead.Metadata["provider"])
}

func setWaitTerminalState(store beads.Store, waitID string, batch map[string]string) error {
	if err := store.SetMetadataBatch(waitID, batch); err != nil {
		return err
	}
	return store.Close(waitID)
}

func retryClosedWait(store beads.Store, wait beads.Bead, now string) (beads.Bead, error) {
	nextAttempt, err := nextWaitDeliveryAttempt(store, wait)
	if err != nil {
		return beads.Bead{}, err
	}
	if nextAttempt == "" {
		nextAttempt = wait.Metadata["delivery_attempt"]
		if nextAttempt == "" {
			nextAttempt = "1"
		}
	}
	meta := retryableWaitMetadata(wait.Metadata)
	meta["state"] = waitStateReady
	meta["ready_at"] = now
	meta["delivery_attempt"] = nextAttempt
	meta["nudge_id"] = ""
	meta["commit_boundary"] = ""
	meta["last_error"] = ""
	meta["closed_at"] = ""
	meta["failed_at"] = ""
	meta["expired_at"] = ""
	meta["canceled_at"] = ""
	meta["created_at"] = now
	meta["retried_from_wait"] = wait.ID
	if sessionID := wait.Metadata["session_id"]; sessionID != "" && store != nil {
		if sessionBead, err := store.Get(sessionID); err == nil {
			if epoch := sessionBead.Metadata["continuation_epoch"]; epoch != "" {
				meta["registered_epoch"] = epoch
			}
			if meta["session_name"] == "" {
				meta["session_name"] = sessionBead.Metadata["session_name"]
			}
		}
	}
	return store.Create(beads.Bead{
		Title:       wait.Title,
		Type:        wait.Type,
		Description: wait.Description,
		Labels:      append([]string(nil), wait.Labels...),
		Metadata:    meta,
	})
}

func nextWaitDeliveryAttempt(store beads.Store, wait beads.Bead) (string, error) {
	if waitDeliveryAttemptUnchanged(wait.Metadata["state"]) {
		return "", nil
	}
	attempt := waitDeliveryAttemptNumber(wait.Metadata["delivery_attempt"])
	nudgeID := wait.Metadata["nudge_id"]
	if nudgeID == "" {
		nudgeID = waitNudgeID(wait)
	}
	if nudgeID == "" || store == nil {
		return strconv.Itoa(attempt + 1), nil
	}
	return nextWaitAttemptFromNudge(store, nudgeID, attempt)
}

func waitDeliveryAttemptUnchanged(state string) bool {
	return state == waitStatePending || state == waitStateReady
}

func waitDeliveryAttemptNumber(raw string) int {
	attempt, err := strconv.Atoi(raw)
	if err != nil || attempt <= 0 {
		return 1
	}
	return attempt
}

func nextWaitAttemptFromNudge(store beads.Store, nudgeID string, attempt int) (string, error) {
	nudge, ok, err := findAnyQueuedNudgeBead(store, nudgeID)
	if err != nil {
		return "", err
	}
	if !ok || isTerminalNudgeState(nudge.Metadata["state"]) {
		return strconv.Itoa(attempt + 1), nil
	}
	return "", nil
}

func isTerminalNudgeState(state string) bool {
	switch state {
	case "accepted_for_injection", "injected", "expired", "failed", "superseded":
		return true
	default:
		return false
	}
}

func withdrawQueuedWaitNudges(cityPath string, nudgeIDs []string) error {
	return nudgequeue.WithdrawWaitNudges(openNudgeBeadStore(cityPath), cityPath, nudgeIDs)
}

func waitLifecycleEnabled() error {
	cityPath, err := resolveCity()
	if err != nil {
		return err
	}
	// Validate config loads successfully. The bead reconciler is always
	// enabled now (legacy reconciler removed), so this just confirms
	// the city is usable.
	_, _, err = config.LoadWithIncludes(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"))
	return err
}
