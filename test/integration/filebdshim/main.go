// Package main provides a tiny bd-compatible shim backed by file beads for
// integration tests that need deterministic local bead operations.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
)

func main() {
	code := run(os.Args[1:], os.Stdout, os.Stderr)
	exit := os.Exit
	exit(code)
}

func run(args []string, stdout, stderr io.Writer) int {
	realBD := strings.TrimSpace(os.Getenv("GC_INTEGRATION_REAL_BD"))
	if len(args) == 0 {
		return proxy(realBD, args, stdout, stderr)
	}

	cityDir, ok := detectFileStoreCity()
	if !ok {
		return proxy(realBD, args, stdout, stderr)
	}

	code, handled, err := runFileStore(cityDir, args, stdout)
	if !handled {
		return proxy(realBD, args, stdout, stderr)
	}
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err) //nolint:errcheck
		return 1
	}
	return code
}

func proxy(realBD string, args []string, stdout, stderr io.Writer) int {
	if realBD == "" {
		fmt.Fprintln(stderr, "bd shim: GC_INTEGRATION_REAL_BD not set") //nolint:errcheck
		return 1
	}
	cmd := exec.Command(realBD, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = os.Environ()
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(stderr, "bd shim: %v\n", err) //nolint:errcheck
		return 1
	}
	return 0
}

func detectFileStoreCity() (string, bool) {
	if strings.TrimSpace(os.Getenv("GC_BEADS")) != "file" {
		return "", false
	}
	if cityDir, ok := configuredFileStoreCity(); ok {
		return cityDir, true
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	return ancestorFileStoreCity(cwd)
}

func configuredFileStoreCity() (string, bool) {
	for _, candidate := range []string{
		strings.TrimSpace(os.Getenv("GC_CITY")),
		strings.TrimSpace(os.Getenv("GC_CITY_PATH")),
	} {
		if candidate != "" && hasFileStore(candidate) {
			return candidate, true
		}
	}
	return "", false
}

func ancestorFileStoreCity(start string) (string, bool) {
	for dir := start; dir != "" && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
		if hasFileStore(dir) {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	return "", false
}

func hasFileStore(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".gc", "beads.json"))
	return err == nil
}

func runFileStore(cityDir string, args []string, stdout io.Writer) (int, bool, error) {
	store, recorder, err := openFileStore(cityDir)
	if err != nil {
		return 0, false, err
	}
	defer recorder.Close() //nolint:errcheck

	switch args[0] {
	case "create":
		return runCreate(store, recorder, args[1:], stdout)
	case "show":
		return runShow(store, args[1:], stdout)
	case "list":
		return runList(store, args[1:], stdout)
	case "ready":
		return runReady(store, args[1:], stdout)
	case "close":
		return runClose(store, recorder, args[1:], stdout)
	case "update":
		return runUpdate(store, recorder, args[1:], stdout)
	default:
		return 0, false, nil
	}
}

//nolint:unparam // The shim keeps an exit-code slot for command compatibility.
func runCreate(store beads.Store, recorder *events.FileRecorder, args []string, stdout io.Writer) (int, bool, error) {
	title, jsonOut, err := parseCreateArgs(args)
	if err != nil {
		return 0, true, err
	}
	created, err := store.Create(beads.Bead{Title: title})
	if err != nil {
		return 0, true, err
	}
	record(recorder, events.BeadCreated, actor(), created.ID, created.Title)
	return 0, true, writeBead(stdout, created, jsonOut, true)
}

//nolint:unparam // The shim keeps an exit-code slot for command compatibility.
func runShow(store beads.Store, args []string, stdout io.Writer) (int, bool, error) {
	id, jsonOut, err := parseShowArgs(args)
	if err != nil {
		return 0, true, err
	}
	bead, err := store.Get(id)
	if err != nil {
		return 0, true, err
	}
	return 0, true, writeBead(stdout, bead, jsonOut, false)
}

//nolint:unparam // The shim keeps an exit-code slot for command compatibility.
func runList(store beads.Store, args []string, stdout io.Writer) (int, bool, error) {
	query, jsonOut, err := parseListArgs(args)
	if err != nil {
		return 0, true, err
	}
	items, err := store.List(query)
	if err != nil {
		return 0, true, err
	}
	return 0, true, writeList(stdout, items, jsonOut)
}

//nolint:unparam // The shim keeps an exit-code slot for command compatibility.
func runReady(store beads.Store, args []string, stdout io.Writer) (int, bool, error) {
	query, jsonOut, err := parseReadyArgs(args)
	if err != nil {
		return 0, true, err
	}
	items, err := store.Ready()
	if err != nil {
		return 0, true, err
	}
	return 0, true, writeList(stdout, beads.ApplyListQuery(items, query), jsonOut)
}

//nolint:unparam // The shim keeps an exit-code slot for command compatibility.
func runClose(store beads.Store, recorder *events.FileRecorder, args []string, stdout io.Writer) (int, bool, error) {
	id, jsonOut, err := parseCloseArgs(args)
	if err != nil {
		return 0, true, err
	}
	if err := store.Close(id); err != nil {
		return 0, true, err
	}
	record(recorder, events.BeadClosed, actor(), id, "")
	if jsonOut {
		_, _ = fmt.Fprintln(stdout, `{"ok":true}`)
	}
	return 0, true, nil
}

//nolint:unparam // The shim keeps an exit-code slot for command compatibility.
func runUpdate(store beads.Store, recorder *events.FileRecorder, args []string, stdout io.Writer) (int, bool, error) {
	id, opts, jsonOut, err := parseUpdateArgs(args)
	if err != nil {
		return 0, true, err
	}
	if err := store.Update(id, opts); err != nil {
		return 0, true, err
	}
	record(recorder, events.BeadUpdated, actor(), id, "")
	if !jsonOut {
		return 0, true, nil
	}
	bead, err := store.Get(id)
	if err != nil {
		return 0, true, err
	}
	return 0, true, writeBead(stdout, bead, true, false)
}

func parseCreateArgs(args []string) (title string, jsonOut bool, err error) {
	for _, arg := range args {
		if arg == "--json" {
			jsonOut = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return "", false, fmt.Errorf("unsupported create flag %q", arg)
		}
		if title == "" {
			title = arg
			continue
		}
		title += " " + arg
	}
	if strings.TrimSpace(title) == "" {
		return "", false, fmt.Errorf("bd create: missing title")
	}
	return title, jsonOut, nil
}

func parseShowArgs(args []string) (id string, jsonOut bool, err error) {
	for _, arg := range args {
		if arg == "--json" {
			jsonOut = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return "", false, fmt.Errorf("unsupported show flag %q", arg)
		}
		if id == "" {
			id = arg
			continue
		}
	}
	if id == "" {
		return "", false, fmt.Errorf("bd show: missing bead id")
	}
	return id, jsonOut, nil
}

func parseCloseArgs(args []string) (id string, jsonOut bool, err error) {
	for _, arg := range args {
		if arg == "--json" {
			jsonOut = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return "", false, fmt.Errorf("unsupported close flag %q", arg)
		}
		if id == "" {
			id = arg
			continue
		}
	}
	if id == "" {
		return "", false, fmt.Errorf("bd close: missing bead id")
	}
	return id, jsonOut, nil
}

func parseListArgs(args []string) (beads.ListQuery, bool, error) {
	q := beads.ListQuery{AllowScan: true}
	jsonOut := false
	argCount := len(args)
	for i := 0; i < argCount; i++ {
		consumed, err := applyListArg(args, i, &q, &jsonOut)
		if err != nil {
			return q, jsonOut, err
		}
		i += consumed
	}
	return q, jsonOut, nil
}

func applyListArg(args []string, index int, query *beads.ListQuery, jsonOut *bool) (int, error) {
	arg := args[index]
	switch arg {
	case "--json":
		*jsonOut = true
		return 0, nil
	case "--all":
		query.IncludeClosed = true
		return 0, nil
	case "--unassigned":
		query.Assignee = ""
		return 0, nil
	case "--assignee", "--status", "--label", "--metadata-field", "--limit":
		value, err := followingFlagValue(args, index)
		if err != nil {
			return 0, fmt.Errorf("unsupported list flag %q", arg)
		}
		return 1, applyListValue(query, arg, value)
	default:
		return 0, applyListInlineArg(query, arg)
	}
}

func applyListInlineArg(query *beads.ListQuery, arg string) error {
	if !strings.HasPrefix(arg, "--") {
		return nil
	}
	key, value, inline := strings.Cut(arg, "=")
	if !inline {
		return fmt.Errorf("unsupported list flag %q", arg)
	}
	return applyListValue(query, key, value)
}

func applyListValue(query *beads.ListQuery, flag, value string) error {
	switch flag {
	case "--assignee":
		query.Assignee = value
	case "--status":
		query.Status = value
	case "--label":
		query.Label = value
	case "--metadata-field":
		return setMetadata(&query.Metadata, value, "metadata-field")
	case "--limit":
		limit, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		query.Limit = limit
	default:
		return fmt.Errorf("unsupported list flag %q", flag)
	}
	return nil
}

func parseReadyArgs(args []string) (beads.ListQuery, bool, error) {
	q, jsonOut, err := parseListArgs(args)
	if err != nil {
		return q, jsonOut, err
	}
	q.AllowScan = true
	q.IncludeClosed = false
	if q.Status == "" {
		q.Status = "open"
	}
	return q, jsonOut, nil
}

func parseUpdateArgs(args []string) (id string, opts beads.UpdateOpts, jsonOut bool, err error) {
	argCount := len(args)
	for i := 0; i < argCount; i++ {
		consumed, handled, applyErr := applyUpdateArg(args, i, &opts, &jsonOut)
		if applyErr != nil {
			return "", opts, false, applyErr
		}
		i += consumed
		if handled {
			continue
		}
		if id != "" {
			return "", opts, false, fmt.Errorf("unexpected update arg %q", args[i])
		}
		id = args[i]
	}
	if id == "" {
		return "", opts, false, fmt.Errorf("bd update: missing bead id")
	}
	return id, opts, jsonOut, nil
}

func applyUpdateArg(args []string, index int, opts *beads.UpdateOpts, jsonOut *bool) (int, bool, error) {
	arg := args[index]
	switch arg {
	case "--json":
		*jsonOut = true
		return 0, true, nil
	case "--claim":
		setClaim(opts)
		return 0, true, nil
	case "--assignee", "--status", "--set-metadata":
		value, err := followingFlagValue(args, index)
		if err != nil {
			return 0, true, fmt.Errorf("unsupported update flag %q", arg)
		}
		return 1, true, applyUpdateValue(opts, arg, value)
	default:
		return applyUpdateInlineArg(opts, arg)
	}
}

func applyUpdateInlineArg(opts *beads.UpdateOpts, arg string) (int, bool, error) {
	if !strings.HasPrefix(arg, "--") {
		return 0, false, nil
	}
	key, value, inline := strings.Cut(arg, "=")
	if inline {
		return 0, true, applyUpdateValue(opts, key, value)
	}
	return 0, true, fmt.Errorf("unsupported update flag %q", arg)
}

func applyUpdateValue(opts *beads.UpdateOpts, flag, value string) error {
	switch flag {
	case "--assignee":
		opts.Assignee = &value
	case "--status":
		opts.Status = &value
	case "--set-metadata":
		return setMetadata(&opts.Metadata, value, "metadata")
	default:
		return fmt.Errorf("unsupported update flag %q", flag)
	}
	return nil
}

func setClaim(opts *beads.UpdateOpts) {
	assignee := actor()
	status := "in_progress"
	opts.Assignee = &assignee
	opts.Status = &status
}

func setMetadata(metadata *map[string]string, assignment, label string) error {
	key, value, ok := strings.Cut(assignment, "=")
	if !ok || key == "" {
		return fmt.Errorf("invalid %s %q", label, assignment)
	}
	if *metadata == nil {
		*metadata = map[string]string{}
	}
	(*metadata)[key] = value
	return nil
}

func followingFlagValue(args []string, index int) (string, error) {
	if index+1 >= len(args) {
		return "", fmt.Errorf("missing value for %s", args[index])
	}
	return args[index+1], nil
}

func openFileStore(cityDir string) (beads.Store, *events.FileRecorder, error) {
	store, err := beads.OpenFileStore(fsys.OSFS{}, filepath.Join(cityDir, ".gc", "beads.json"))
	if err != nil {
		return nil, nil, err
	}
	store.SetLocker(beads.NewFileFlock(filepath.Join(cityDir, ".gc", "beads.json.lock")))
	recorder, err := events.NewFileRecorder(filepath.Join(cityDir, ".gc", "events.jsonl"), io.Discard)
	if err != nil {
		return nil, nil, err
	}
	return store, recorder, nil
}

func actor() string {
	for _, key := range []string{"BEADS_ACTOR", "GC_SESSION_NAME", "GC_AGENT"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return "human"
}

func record(recorder *events.FileRecorder, eventType string, actorName, subject, message string) {
	recorder.Record(events.Event{
		Type:    eventType,
		Actor:   actorName,
		Subject: subject,
		Message: message,
	})
}

func writeBead(stdout io.Writer, b beads.Bead, jsonOut bool, created bool) error {
	if jsonOut {
		return json.NewEncoder(stdout).Encode(beadWireMap(b))
	}
	if created {
		_, err := fmt.Fprintf(stdout, "Created bead: %s\n", b.ID)
		return err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "ID: %s\n", b.ID)
	fmt.Fprintf(&sb, "Title: %s\n", b.Title)
	fmt.Fprintf(&sb, "Status: %s\n", b.Status)
	if b.Assignee != "" {
		fmt.Fprintf(&sb, "Assignee: %s\n", b.Assignee)
	}
	_, err := io.WriteString(stdout, sb.String())
	return err
}

func writeList(stdout io.Writer, items []beads.Bead, jsonOut bool) error {
	if jsonOut {
		out := make([]map[string]any, 0, len(items))
		for _, b := range items {
			out = append(out, beadWireMap(b))
		}
		return json.NewEncoder(stdout).Encode(out)
	}
	if len(items) == 0 {
		_, err := fmt.Fprintln(stdout, "No beads.")
		return err
	}
	for _, b := range items {
		if _, err := fmt.Fprintf(stdout, "%s  %s  %s\n", b.ID, b.Status, b.Title); err != nil {
			return err
		}
	}
	return nil
}

func beadWireMap(b beads.Bead) map[string]any {
	return map[string]any{
		"id":         b.ID,
		"title":      b.Title,
		"status":     b.Status,
		"assignee":   b.Assignee,
		"type":       b.Type,
		"created_at": b.CreatedAt,
		"updated_at": b.CreatedAt,
		"metadata":   b.Metadata,
	}
}
