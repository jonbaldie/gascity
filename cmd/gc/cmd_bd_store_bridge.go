package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/spf13/cobra"
)

type bdStoreBridgeCreateRequest struct {
	Title       string            `json:"title"`
	Type        string            `json:"type,omitempty"`
	Priority    *int              `json:"priority,omitempty"`
	Labels      []string          `json:"labels,omitempty"`
	ParentID    string            `json:"parent_id,omitempty"`
	Ref         string            `json:"ref,omitempty"`
	Needs       []string          `json:"needs,omitempty"`
	Description string            `json:"description,omitempty"`
	Assignee    string            `json:"assignee,omitempty"`
	From        string            `json:"from,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

type bdStoreBridgeUpdateRequest struct {
	Title        *string           `json:"title,omitempty"`
	Status       *string           `json:"status,omitempty"`
	Type         *string           `json:"type,omitempty"`
	Priority     *int              `json:"priority,omitempty"`
	Description  *string           `json:"description,omitempty"`
	ParentID     *string           `json:"parent_id,omitempty"`
	Assignee     *string           `json:"assignee,omitempty"`
	Labels       []string          `json:"labels,omitempty"`
	RemoveLabels []string          `json:"remove_labels,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

type bdStoreBridgeBead struct {
	ID          string            `json:"id"`
	Title       string            `json:"title"`
	Status      string            `json:"status"`
	Type        string            `json:"type"`
	Priority    *int              `json:"priority,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
	Assignee    string            `json:"assignee,omitempty"`
	From        string            `json:"from,omitempty"`
	ParentID    string            `json:"parent_id,omitempty"`
	Ref         string            `json:"ref,omitempty"`
	Needs       []string          `json:"needs,omitempty"`
	Description string            `json:"description,omitempty"`
	Labels      []string          `json:"labels,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

type bdStoreBridgeFlags struct {
	dir  string
	host string
	port string
	user string
}

func newBdStoreBridgeCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:                "bd-store-bridge <op> [args...]",
		Short:              "Internal bd-backed exec store bridge",
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, args []string) error {
			op, opArgs, dir, host, port, user, err := parseBdStoreBridgeCommandArgs(args)
			if err != nil {
				fmt.Fprintf(stderr, "gc bd-store-bridge: %v\n", err) //nolint:errcheck
				return errExit
			}
			if err := runBdStoreBridge(op, opArgs, dir, host, port, user, os.Stdin, stdout); err != nil {
				fmt.Fprintf(stderr, "gc bd-store-bridge: %v\n", err) //nolint:errcheck
				return errExit
			}
			return nil
		},
	}
	return cmd
}

func parseBdStoreBridgeCommandArgs(args []string) (op string, opArgs []string, dir, host, port, user string, err error) {
	flags := bdStoreBridgeFlags{user: "root"}
	i := 0
	argCount := len(args)
	for i < argCount {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if !strings.HasPrefix(arg, "-") {
			break
		}
		name, value, next, flagErr := parseBdStoreBridgeFlag(args, i)
		if flagErr != nil {
			return "", nil, "", "", "", "", flagErr
		}
		if err := applyBdStoreBridgeFlag(&flags, name, value); err != nil {
			return "", nil, "", "", "", "", err
		}
		i = next
	}
	if i >= len(args) {
		return "", nil, "", "", "", "", fmt.Errorf("usage: bd-store-bridge --dir <dir> --host <host> --port <port> <op> [args...]")
	}
	return args[i], args[i+1:], flags.dir, flags.host, flags.port, flags.user, nil
}

// parseBdStoreBridgeFlag reads one bridge flag and its required value.
func parseBdStoreBridgeFlag(args []string, index int) (string, string, int, error) {
	name, value, hasValue := strings.Cut(args[index], "=")
	if hasValue {
		return name, value, index + 1, nil
	}
	if index+1 >= len(args) {
		return "", "", 0, fmt.Errorf("flag %s requires a value", name)
	}
	return name, args[index+1], index + 2, nil
}

// applyBdStoreBridgeFlag stores one supported bridge flag value.
func applyBdStoreBridgeFlag(flags *bdStoreBridgeFlags, name, value string) error {
	switch name {
	case "--dir":
		flags.dir = value
	case "--host":
		flags.host = value
	case "--port":
		flags.port = value
	case "--user":
		flags.user = value
	default:
		return fmt.Errorf("unknown bridge flag %s", name)
	}
	return nil
}

func bdStoreBridgePassword() string {
	password := strings.TrimSpace(os.Getenv("GC_DOLT_PASSWORD"))
	if password == "" {
		password = strings.TrimSpace(os.Getenv("BEADS_DOLT_PASSWORD"))
	}
	return password
}

func runBdStoreBridge(op string, args []string, dir, host, port, user string, stdin io.Reader, stdout io.Writer) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("missing --dir")
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("missing --host")
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("missing --port")
	}
	password := bdStoreBridgePassword()
	store := beads.NewBdStore(dir, beads.ExecCommandRunnerWithEnv(bdStoreBridgeEnv(dir, host, port, user, password)))
	return runBdStoreBridgeOperation(op, store, args, stdin, stdout)
}

type bdStoreBridgeOperation func(beads.Store, []string, io.Reader, io.Writer) error

func runBdStoreBridgeOperation(op string, store beads.Store, args []string, stdin io.Reader, stdout io.Writer) error {
	operations := []struct {
		name string
		run  bdStoreBridgeOperation
	}{
		{name: "create", run: runBdStoreBridgeCreate},
		{name: "get", run: runBdStoreBridgeGet},
		{name: "update", run: runBdStoreBridgeUpdate},
		{name: "close", run: runBdStoreBridgeClose},
		{name: "list", run: runBdStoreBridgeList},
		{name: "ready", run: runBdStoreBridgeReady},
		{name: "children", run: runBdStoreBridgeChildren},
		{name: "list-by-label", run: runBdStoreBridgeListByLabel},
		{name: "set-metadata", run: runBdStoreBridgeSetMetadata},
		{name: "delete", run: runBdStoreBridgeDelete},
		{name: "dep-add", run: runBdStoreBridgeDepAdd},
		{name: "dep-remove", run: runBdStoreBridgeDepRemove},
		{name: "dep-list", run: runBdStoreBridgeDepList},
	}
	for _, operation := range operations {
		if operation.name == op {
			return operation.run(store, args, stdin, stdout)
		}
	}
	return fmt.Errorf("unsupported operation %q", op)
}

func runBdStoreBridgeCreate(store beads.Store, _ []string, stdin io.Reader, stdout io.Writer) error {
	var req bdStoreBridgeCreateRequest
	if err := decodeJSON(stdin, &req); err != nil {
		return err
	}
	created, err := store.Create(beads.Bead{
		Title:       req.Title,
		Type:        req.Type,
		Priority:    req.Priority,
		Labels:      req.Labels,
		ParentID:    req.ParentID,
		Ref:         req.Ref,
		Needs:       req.Needs,
		Description: req.Description,
		Assignee:    req.Assignee,
		From:        req.From,
		Metadata:    req.Metadata,
	})
	if err != nil {
		return err
	}
	return writeJSON(stdout, bridgeBead(created))
}

func runBdStoreBridgeGet(store beads.Store, args []string, _ io.Reader, stdout io.Writer) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: get <id>")
	}
	bead, err := store.Get(args[0])
	if err != nil {
		return err
	}
	return writeJSON(stdout, bridgeBead(bead))
}

func runBdStoreBridgeUpdate(store beads.Store, args []string, stdin io.Reader, _ io.Writer) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: update <id>")
	}
	var req bdStoreBridgeUpdateRequest
	if err := decodeJSON(stdin, &req); err != nil {
		return err
	}
	return store.Update(args[0], beads.UpdateOpts{
		Title:        req.Title,
		Status:       req.Status,
		Type:         req.Type,
		Priority:     req.Priority,
		Description:  req.Description,
		ParentID:     req.ParentID,
		Assignee:     req.Assignee,
		Labels:       req.Labels,
		RemoveLabels: req.RemoveLabels,
		Metadata:     req.Metadata,
	})
}

func runBdStoreBridgeClose(store beads.Store, args []string, _ io.Reader, _ io.Writer) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: close <id>")
	}
	return store.Close(args[0])
}

func runBdStoreBridgeList(store beads.Store, args []string, _ io.Reader, stdout io.Writer) error {
	query, err := parseBdStoreBridgeListQuery(args)
	if err != nil {
		return err
	}
	items, err := store.List(query)
	if err != nil {
		return err
	}
	return writeJSON(stdout, bridgeBeads(items))
}

func parseBdStoreBridgeListQuery(args []string) (beads.ListQuery, error) {
	query := beads.ListQuery{AllowScan: true}
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "--status="):
			query.Status = strings.TrimPrefix(arg, "--status=")
		case strings.HasPrefix(arg, "--assignee="):
			query.Assignee = strings.TrimPrefix(arg, "--assignee=")
		case strings.HasPrefix(arg, "--type="):
			query.Type = strings.TrimPrefix(arg, "--type=")
		case strings.HasPrefix(arg, "--limit="):
			parsed, err := strconv.Atoi(strings.TrimPrefix(arg, "--limit="))
			if err != nil {
				return beads.ListQuery{}, fmt.Errorf("parse limit %q: %w", arg, err)
			}
			query.Limit = parsed
		}
	}
	return query, nil
}

func runBdStoreBridgeReady(store beads.Store, _ []string, _ io.Reader, stdout io.Writer) error {
	items, err := beads.ReadyLive(store)
	if err != nil {
		return err
	}
	return writeJSON(stdout, bridgeBeads(items))
}

func runBdStoreBridgeChildren(store beads.Store, args []string, _ io.Reader, stdout io.Writer) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: children <parent-id>")
	}
	items, err := store.Children(args[0], beads.IncludeClosed)
	if err != nil {
		return err
	}
	return writeJSON(stdout, bridgeBeads(items))
}

func runBdStoreBridgeListByLabel(store beads.Store, args []string, _ io.Reader, stdout io.Writer) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: list-by-label <label> [limit]")
	}
	limit, err := parseBdStoreBridgeLimit(args)
	if err != nil {
		return err
	}
	items, err := store.ListByLabel(args[0], limit, beads.IncludeClosed)
	if err != nil {
		return err
	}
	return writeJSON(stdout, bridgeBeads(items))
}

func parseBdStoreBridgeLimit(args []string) (int, error) {
	if len(args) <= 1 || strings.TrimSpace(args[1]) == "" {
		return 0, nil
	}
	limit, err := strconv.Atoi(args[1])
	if err != nil {
		return 0, fmt.Errorf("parse limit %q: %w", args[1], err)
	}
	return limit, nil
}

func runBdStoreBridgeSetMetadata(store beads.Store, args []string, stdin io.Reader, _ io.Writer) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: set-metadata <id> <key>")
	}
	value, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("read stdin: %w", err)
	}
	return store.SetMetadata(args[0], args[1], string(value))
}

func runBdStoreBridgeDelete(store beads.Store, args []string, _ io.Reader, _ io.Writer) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: delete <id>")
	}
	return store.Delete(args[len(args)-1])
}

func runBdStoreBridgeDepAdd(store beads.Store, args []string, _ io.Reader, _ io.Writer) error {
	if len(args) < 3 {
		return fmt.Errorf("usage: dep-add <issue-id> <depends-on-id> <type>")
	}
	return store.DepAdd(args[0], args[1], args[2])
}

func runBdStoreBridgeDepRemove(store beads.Store, args []string, _ io.Reader, _ io.Writer) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: dep-remove <issue-id> <depends-on-id>")
	}
	return store.DepRemove(args[0], args[1])
}

func runBdStoreBridgeDepList(store beads.Store, args []string, _ io.Reader, stdout io.Writer) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: dep-list <id> [direction]")
	}
	direction := ""
	if len(args) > 1 {
		direction = args[1]
	}
	deps, err := store.DepList(args[0], direction)
	if err != nil {
		return err
	}
	return writeJSON(stdout, deps)
}

func bdStoreBridgeEnv(dir, host, port, user, password string) map[string]string {
	env := map[string]string{}
	for _, key := range []string{
		"BEADS_DIR",
		"BEADS_CREDENTIALS_FILE",
		"BEADS_DOLT_AUTO_START",
		"BEADS_DOLT_DATABASE",
		"BEADS_DOLT_PASSWORD",
		"BEADS_DOLT_SERVER_DATABASE",
		"BEADS_DOLT_SERVER_HOST",
		"BEADS_DOLT_SERVER_PORT",
		"BEADS_DOLT_SERVER_USER",
		"GC_BEADS",
		"GC_BEADS_PREFIX",
		"GC_DOLT_DATABASE",
		"GC_DOLT_HOST",
		"GC_DOLT_PASSWORD",
		"GC_DOLT_PORT",
		"GC_DOLT_USER",
	} {
		env[key] = ""
	}
	env["BEADS_DIR"] = dir + "/.beads"
	env["GC_DOLT_HOST"] = host
	env["BEADS_DOLT_SERVER_HOST"] = host
	env["GC_DOLT_PORT"] = port
	env["BEADS_DOLT_SERVER_PORT"] = port
	env["GC_DOLT_USER"] = user
	env["BEADS_DOLT_SERVER_USER"] = user
	env["GC_DOLT_PASSWORD"] = password
	env["BEADS_DOLT_PASSWORD"] = password
	env["BEADS_DOLT_AUTO_START"] = "0"
	return env
}

func decodeJSON(r io.Reader, dest any) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("read stdin: %w", err)
	}
	payload := strings.TrimSpace(string(data))
	if payload == "" {
		payload = "{}"
	}
	if err := json.Unmarshal([]byte(payload), dest); err != nil {
		return fmt.Errorf("parse stdin JSON: %w", err)
	}
	return nil
}

func writeJSON(w io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal JSON: %w", err)
	}
	if _, err := fmt.Fprintln(w, string(data)); err != nil {
		return fmt.Errorf("write stdout: %w", err)
	}
	return nil
}

func bridgeBeads(items []beads.Bead) []bdStoreBridgeBead {
	out := make([]bdStoreBridgeBead, 0, len(items))
	for _, item := range items {
		out = append(out, bridgeBead(item))
	}
	return out
}

func bridgeBead(item beads.Bead) bdStoreBridgeBead {
	return bdStoreBridgeBead{
		ID:          item.ID,
		Title:       item.Title,
		Status:      item.Status,
		Type:        item.Type,
		Priority:    item.Priority,
		CreatedAt:   item.CreatedAt,
		Assignee:    item.Assignee,
		From:        item.From,
		ParentID:    item.ParentID,
		Ref:         item.Ref,
		Needs:       item.Needs,
		Description: item.Description,
		Labels:      item.Labels,
		Metadata:    item.Metadata,
	}
}
