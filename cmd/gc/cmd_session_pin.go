package main

import (
	"fmt"
	"io"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/spf13/cobra"
)

func newSessionPinCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "pin <session-id-or-alias>",
		Short: "Keep a session awake",
		Long: `Keep a session awake by setting its durable pin override.

Pinning does not clear suspend holds or other hard blockers. If the target is
a configured named session that has not been materialized yet, pin creates its
canonical bead so the reconciler can start it when unblocked.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdSessionPin(args, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newSessionUnpinCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "unpin <session-id-or-alias>",
		Short: "Remove a session awake pin",
		Long: `Remove only the durable pin override from a session.

Unpinning does not force an immediate stop. The reconciler will apply the
normal wake/sleep rules on its next pass.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdSessionUnpin(args, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func cmdSessionPin(args []string, stdout, stderr io.Writer) int {
	return cmdSessionSetPin(args, true, stdout, stderr)
}

func cmdSessionUnpin(args []string, stdout, stderr io.Writer) int {
	return cmdSessionSetPin(args, false, stdout, stderr)
}

type sessionPinContext struct {
	store   beads.Store
	city    string
	cityErr error
	cfg     *config.City
}

func sessionPinAction(pinned bool) string {
	if pinned {
		return "pin"
	}
	return "unpin"
}

func loadSessionPinContext(action string, stderr io.Writer) (sessionPinContext, int) {
	store, code := openCityStore(stderr, "gc session "+action)
	if store == nil {
		return sessionPinContext{}, code
	}
	cityPath, cityErr := resolveCity()
	var cfg *config.City
	if cityErr == nil {
		cfg, _ = loadCityConfig(cityPath, stderr)
	}
	return sessionPinContext{store: store, city: cityPath, cityErr: cityErr, cfg: cfg}, 0
}

func resolveSessionPinTarget(ctx sessionPinContext, target string, pinned bool) (string, bool, error) {
	if !pinned {
		id, err := resolveSessionIDWithConfig(ctx.city, ctx.cfg, ctx.store, target)
		return id, false, err
	}
	id, err := resolveSessionIDWithConfig(ctx.city, ctx.cfg, ctx.store, target)
	if err == nil {
		return id, false, nil
	}
	id, err = resolveSessionIDMaterializingNamedWithMetadata(ctx.city, ctx.cfg, ctx.store, target, map[string]string{
		"pin_awake":            "true",
		"pending_create_claim": "",
	})
	return id, err == nil, err
}

func validateSessionPinTarget(store beads.Store, id string) (beads.Bead, error) {
	b, err := store.Get(id)
	if err != nil {
		return beads.Bead{}, err
	}
	if !session.IsSessionBeadOrRepairable(b) {
		return beads.Bead{}, fmt.Errorf("%s is not a session", id)
	}
	session.RepairEmptyType(store, &b)
	if b.Status == "closed" {
		return beads.Bead{}, fmt.Errorf("session %s is closed", id)
	}
	return b, nil
}

func updateSessionPinMetadata(store beads.Store, id string, pinned, materialized bool) error {
	if materialized {
		return nil
	}
	value := ""
	if pinned {
		value = "true"
	}
	return store.SetMetadata(id, "pin_awake", value)
}

func writeSessionPinConfirmation(stdout io.Writer, id string, pinned bool) {
	if pinned {
		fmt.Fprintf(stdout, "Session %s pinned awake.\n", id) //nolint:errcheck
		return
	}
	fmt.Fprintf(stdout, "Session %s unpinned.\n", id) //nolint:errcheck
}

func cmdSessionSetPin(args []string, pinned bool, stdout, stderr io.Writer) int {
	action := sessionPinAction(pinned)
	ctx, code := loadSessionPinContext(action, stderr)
	if ctx.store == nil {
		return code
	}

	id, materializedForPin, err := resolveSessionPinTarget(ctx, args[0], pinned)
	if err != nil {
		fmt.Fprintf(stderr, "gc session %s: %v\n", action, err) //nolint:errcheck
		return 1
	}

	_, err = validateSessionPinTarget(ctx.store, id)
	if err != nil {
		fmt.Fprintf(stderr, "gc session %s: %v\n", action, err) //nolint:errcheck
		return 1
	}
	if err := updateSessionPinMetadata(ctx.store, id, pinned, materializedForPin); err != nil {
		fmt.Fprintf(stderr, "gc session %s: updating metadata: %v\n", action, err) //nolint:errcheck
		return 1
	}
	pokeSessionPinController(ctx.cityErr, ctx.city)

	writeSessionPinConfirmation(stdout, id, pinned)
	return 0
}

func pokeSessionPinController(cityErr error, cityPath string) {
	if cityErr != nil || !cityUsesManagedReconciler(cityPath) {
		return
	}
	_ = pokeController(cityPath)
}
