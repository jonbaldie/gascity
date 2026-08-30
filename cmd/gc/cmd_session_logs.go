package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	workdirutil "github.com/gastownhall/gascity/internal/workdir"
	"github.com/gastownhall/gascity/internal/worker"
	"github.com/spf13/cobra"
)

func newSessionLogsCmd(stdout, stderr io.Writer) *cobra.Command {
	var follow bool
	var tail int
	cmd := &cobra.Command{
		Use:   "logs <session>",
		Short: "Show session logs for a session",
		Long: `Show structured session log messages from a session's JSONL file.

Reads the session log, resolves the conversation DAG, and prints
messages in chronological order. Searches default paths (~/.claude/projects/)
and any extra paths from [daemon] observe_paths in city.toml.

Use --tail to print only the last N transcript entries (0 = all).
Semantics match Unix 'tail -n': '--tail 5' prints the final 5 entries,
not the first 5. A single assistant turn with multiple tool-use blocks
still counts as one entry. Compact-boundary dividers count as entries
when they fall inside the final window.

Compatibility note: before 1.0, --tail mapped to compaction segments.
As of 1.0, --tail trims the displayed transcript entry window instead.
The HTTP API's tail query parameter still uses compaction-segment
semantics.
Use -f to follow new messages as they arrive.`,
		Example: `  gc session logs mayor
  gc session logs mayor --tail 2
  gc session logs gc-123 --tail 20
  gc session logs gc-123 --tail 0
  gc session logs s-gc-123 -f`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdSessionLogs(args, follow, tail, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Follow new messages as they arrive")
	cmd.Flags().IntVar(&tail, "tail", 10, "Number of most recent transcript entries to show (0 = all; compact dividers count as entries)")
	return cmd
}

// cmdSessionLogs is the CLI entry point for viewing session logs.
func cmdSessionLogs(args []string, follow bool, tail int, stdout, stderr io.Writer) int {
	identifier := args[0]

	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc session logs: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc session logs: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	searchPaths := worker.MergeSearchPaths(cfg.Daemon.ObservePaths)

	store, err := tryOpenCityStore()
	var (
		path     string
		provider string
		ok       bool
	)
	if err == nil && store != nil {
		path, provider, ok = resolveStoredSessionLogSource(cityPath, cfg, store, identifier, searchPaths)
	}
	if !ok {
		workDir, found := resolveConfiguredSessionLogContext(cityPath, cfg, identifier)
		if !found {
			fmt.Fprintf(stderr, "gc session logs: session %q not found\n", identifier) //nolint:errcheck // best-effort stderr
			return 1
		}
		path = resolveSessionLogPath(searchPaths, sessionLogContext{workDir: workDir})
	}
	if path == "" {
		fmt.Fprintf(stderr, "gc session logs: no session file found for %q\n", identifier) //nolint:errcheck // best-effort stderr
		return 1
	}

	return doSessionLogs(path, provider, follow, tail, stdout, stderr)
}

func resolveSessionLogPath(searchPaths []string, logCtx sessionLogContext) string {
	factory, err := worker.NewFactory(worker.FactoryConfig{SearchPaths: searchPaths})
	if err != nil {
		return ""
	}
	return factory.DiscoverTranscript(logCtx.provider, logCtx.workDir, logCtx.sessionKey)
}

func resolveStoredSessionLogSource(cityPath string, cfg *config.City, store beads.Store, identifier string, searchPaths []string) (string, string, bool) {
	logCtx, ok := resolveSessionLogContext(cityPath, cfg, store, identifier)
	if !ok {
		return "", "", false
	}
	if logCtx.sessionID != "" {
		handle, err := workerHandleForSessionWithConfig(cityPath, store, newSessionProvider(), cfg, logCtx.sessionID)
		if err == nil {
			if path, pathErr := handle.TranscriptPath(context.Background()); pathErr == nil && strings.TrimSpace(path) != "" {
				return path, logCtx.provider, true
			}
		}
	}
	path := resolveSessionLogPath(searchPaths, logCtx)
	if path == "" && canFallbackStoredSessionLogByWorkDir(store, logCtx) {
		factory, err := worker.NewFactory(worker.FactoryConfig{SearchPaths: searchPaths})
		if err == nil {
			path = factory.DiscoverWorkDirTranscript(logCtx.provider, logCtx.workDir)
		}
	}
	return path, logCtx.provider, true
}

type sessionLogContext struct {
	sessionID  string
	workDir    string
	sessionKey string
	provider   string
}

func resolveSessionLogContext(cityPath string, cfg *config.City, store beads.Store, identifier string) (sessionLogContext, bool) {
	if store == nil {
		return sessionLogContext{}, false
	}
	sessionID, err := resolveSessionIDAllowClosedWithConfig(cityPath, cfg, store, identifier)
	if err != nil {
		return sessionLogContext{}, false
	}
	b, err := store.Get(sessionID)
	if err != nil {
		return sessionLogContext{}, false
	}
	workDir := strings.TrimSpace(b.Metadata["work_dir"])
	if workDir == "" {
		return sessionLogContext{}, false
	}
	provider := strings.TrimSpace(b.Metadata["provider_kind"])
	if provider == "" {
		provider = strings.TrimSpace(b.Metadata["provider"])
	}
	return sessionLogContext{
		sessionID:  sessionID,
		workDir:    workDir,
		sessionKey: strings.TrimSpace(b.Metadata["session_key"]),
		provider:   provider,
	}, true
}

func canFallbackStoredSessionLogByWorkDir(store beads.Store, logCtx sessionLogContext) bool {
	if store == nil || strings.TrimSpace(logCtx.sessionID) == "" || strings.TrimSpace(logCtx.workDir) == "" {
		return false
	}
	all, err := store.ListByLabel(sessionpkg.LabelSession, 0)
	if err != nil {
		return false
	}
	return storedSessionLogWorkDirMatchCount(all, logCtx) == 1
}

func storedSessionLogWorkDirMatchCount(all []beads.Bead, logCtx sessionLogContext) int {
	matches := 0
	for _, b := range all {
		if !storedSessionLogWorkDirMatches(b, logCtx) {
			continue
		}
		matches++
		if matches > 1 {
			return matches
		}
	}
	return matches
}

func storedSessionLogWorkDirMatches(b beads.Bead, logCtx sessionLogContext) bool {
	if strings.TrimSpace(b.Metadata["work_dir"]) != logCtx.workDir {
		return false
	}
	provider := strings.TrimSpace(b.Metadata["provider_kind"])
	if provider == "" {
		provider = strings.TrimSpace(b.Metadata["provider"])
	}
	return logCtx.provider == "" || provider == "" || provider == logCtx.provider
}

func resolveConfiguredSessionLogContext(cityPath string, cfg *config.City, identifier string) (string, bool) {
	if cfg == nil {
		return "", false
	}
	identifier = normalizeNamedSessionTarget(identifier)
	if identifier == "" {
		return "", false
	}
	cityName := loadedCityName(cfg, cityPath)
	if workDir, matched, ok := resolveConfiguredNamedSessionLogContext(cityPath, cfg, cityName, identifier); matched {
		return workDir, ok
	}
	return resolveConfiguredAgentSessionLogContext(cityPath, cfg, identifier)
}

func resolveConfiguredNamedSessionLogContext(cityPath string, cfg *config.City, cityName, identifier string) (string, bool, bool) {
	spec, ok, _ := findNamedSessionSpecForTarget(cfg, cityName, identifier)
	if !ok || spec.Agent == nil {
		return "", false, false
	}
	workDirQualifiedName := workdirutil.SessionQualifiedName(cityPath, *spec.Agent, cfg.Rigs, spec.Identity, "")
	workDir, err := resolveWorkDirForQualifiedName(cityPath, cfg, spec.Agent, workDirQualifiedName)
	if err != nil || strings.TrimSpace(workDir) == "" {
		return "", true, false
	}
	return workDir, true, true
}

func resolveConfiguredAgentSessionLogContext(cityPath string, cfg *config.City, identifier string) (string, bool) {
	for i := range cfg.Agents {
		agentCfg := cfg.Agents[i]
		if agentCfg.SupportsInstanceExpansion() || strings.TrimSpace(agentCfg.QualifiedName()) != identifier {
			continue
		}
		workDir, err := resolveWorkDir(cityPath, cfg, &agentCfg)
		if err != nil || strings.TrimSpace(workDir) == "" {
			return "", false
		}
		return workDir, true
	}
	return "", false
}

// doSessionLogs reads the session file and prints messages. If follow is true,
// it polls for new messages every 2 seconds.
//
// The tail parameter specifies how many of the most recent log entries to
// print (0 = all). Semantics match the conventional Unix `tail -n` flag:
// `--tail 5` prints the LAST 5 entries of the transcript, not the first 5.
func doSessionLogs(path, provider string, follow bool, tail int, stdout, stderr io.Writer) int {
	if tail < 0 {
		fmt.Fprintln(stderr, "gc session logs: --tail must be >= 0") //nolint:errcheck // best-effort stderr
		return 1
	}
	factory, err := worker.NewFactory(worker.FactoryConfig{})
	if err != nil {
		fmt.Fprintf(stderr, "gc session logs: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	return runSessionLogs(factory, provider, path, follow, tail, stdout, stderr, time.Sleep, readSessionFile)
}

type sessionLogsReader func(factory *worker.Factory, provider, path string) (*worker.TranscriptSession, error)

func runSessionLogs(factory *worker.Factory, provider, path string, follow bool, tail int, stdout, stderr io.Writer, sleep func(time.Duration), read sessionLogsReader) int {
	// Always read the full session; apply tail trimming locally so semantics
	// are a true "last N entries" window regardless of compaction boundaries.
	sess, readErr := read(factory, provider, path)
	if readErr != nil {
		fmt.Fprintf(stderr, "gc session logs: %v\n", readErr) //nolint:errcheck // best-effort stderr
		return 1
	}

	seen := seedSessionLogMessages(sess.Messages)
	printSessionLogTail(stdout, sess.Messages, tail)
	if !follow {
		return 0
	}
	return followSessionLogs(factory, provider, path, stdout, stderr, sleep, read, seen)
}

func seedSessionLogMessages(messages []*worker.TranscriptEntry) map[string]bool {
	seen := make(map[string]bool, len(messages))
	for _, msg := range messages {
		seen[msg.UUID] = true
	}
	return seen
}

func printSessionLogTail(stdout io.Writer, messages []*worker.TranscriptEntry, tail int) {
	for _, msg := range tailMessages(messages, tail) {
		printLogEntry(stdout, msg)
	}
}

func followSessionLogs(factory *worker.Factory, provider, path string, stdout, stderr io.Writer, sleep func(time.Duration), read sessionLogsReader, seen map[string]bool) int {
	// Follow mode: poll every 2 seconds for new messages.
	// Use tail=0 (all) for re-reads so compaction boundaries don't cause
	// missed messages. The seen map prevents re-printing.
	const maxConsecErrors = 5
	consecErrors := 0
	for {
		sleep(2 * time.Second)

		sess, readErr := read(factory, provider, path)
		if readErr != nil {
			consecErrors++
			if consecErrors >= maxConsecErrors {
				fmt.Fprintf(stderr, "gc session logs: %d consecutive read errors, last: %v\n", consecErrors, readErr) //nolint:errcheck // best-effort stderr
				return 1
			}
			continue
		}
		consecErrors = 0

		for _, msg := range sess.Messages {
			if seen[msg.UUID] {
				continue
			}
			printLogEntry(stdout, msg)
			seen[msg.UUID] = true
		}
	}
}

func readSessionFile(factory *worker.Factory, provider, path string) (*worker.TranscriptSession, error) {
	result, err := factory.ReadTranscript(worker.TranscriptRequest{
		Provider:        provider,
		TranscriptPath:  path,
		TailCompactions: 0,
	})
	if err != nil {
		return nil, err
	}
	return result.Session, nil
}

// tailMessages returns the last n entries of msgs. When n <= 0 the full slice
// is returned unchanged. When n >= len(msgs) the full slice is also returned.
// Implements the --tail semantics: "last N log entries" (matches Unix
// `tail -n` rather than "N compaction segments").
func tailMessages(msgs []*worker.TranscriptEntry, n int) []*worker.TranscriptEntry {
	if n <= 0 || n >= len(msgs) {
		return msgs
	}
	return msgs[len(msgs)-n:]
}

// resolveMessage handles both message formats found in Claude JSONL files:
// object format: {"role":"user","content":"hello"}
// string format: "{\"role\":\"user\",\"content\":\"hello\"}" (escaped JSON string)
// Returns the message content struct if parseable.
func resolveMessage(raw json.RawMessage) *worker.TranscriptMessageContent {
	if len(raw) == 0 {
		return nil
	}
	// Try object format first.
	var mc worker.TranscriptMessageContent
	if err := json.Unmarshal(raw, &mc); err == nil && mc.Role != "" {
		return &mc
	}
	// Try string format (JSON-encoded string containing the object).
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if err := json.Unmarshal([]byte(s), &mc); err == nil && mc.Role != "" {
			return &mc
		}
	}
	return nil
}

// printLogEntry prints a single session log entry to stdout.
func printLogEntry(w io.Writer, e *worker.TranscriptEntry) {
	if e.IsCompactBoundary() {
		fmt.Fprintln(w, "── context compacted ──") //nolint:errcheck
		return
	}

	ts, typeStr := sessionLogEntryPrefix(e)

	mc := resolveMessage(e.Message)
	if mc == nil {
		printUnresolvedLogEntry(w, ts, typeStr, e.Message)
		return
	}

	if printResolvedLogMessage(w, ts, typeStr, mc) {
		return
	}

	printRawLogContent(w, ts, typeStr, mc.Content)
}

func sessionLogEntryPrefix(e *worker.TranscriptEntry) (string, string) {
	ts := ""
	if !e.Timestamp.IsZero() {
		ts = e.Timestamp.Format("15:04:05") + " "
	}
	return ts, strings.ToUpper(e.Type)
}

func printUnresolvedLogEntry(w io.Writer, ts, typeStr string, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	fmt.Fprintf(w, "%s[%s] %s\n", ts, typeStr, truncateLogContent(raw)) //nolint:errcheck
}

func printResolvedLogMessage(w io.Writer, ts, typeStr string, mc *worker.TranscriptMessageContent) bool {
	var text string
	if json.Unmarshal(mc.Content, &text) == nil && text != "" {
		fmt.Fprintf(w, "%s[%s] %s\n", ts, typeStr, text) //nolint:errcheck
		return true
	}
	return printLogContentBlocks(w, ts, typeStr, mc.Content)
}

func printLogContentBlocks(w io.Writer, ts, typeStr string, raw json.RawMessage) bool {
	var blocks []worker.TranscriptContentBlock
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) == 0 {
		return false
	}
	for _, block := range blocks {
		printLogContentBlock(w, ts, typeStr, block)
	}
	return true
}

func printLogContentBlock(w io.Writer, ts, typeStr string, block worker.TranscriptContentBlock) {
	switch block.Type {
	case "text":
		if block.Text != "" {
			fmt.Fprintf(w, "%s[%s] %s\n", ts, typeStr, block.Text) //nolint:errcheck
		}
	case "tool_use":
		fmt.Fprintf(w, "%s[%s] tool_use: %s\n", ts, typeStr, block.Name) //nolint:errcheck
	case "tool_result":
		if block.IsError {
			fmt.Fprintf(w, "%s[%s] tool_result: error\n", ts, typeStr) //nolint:errcheck
		}
	}
}

func printRawLogContent(w io.Writer, ts, typeStr string, raw json.RawMessage) {
	fmt.Fprintf(w, "%s[%s] %s\n", ts, typeStr, truncateLogContent(raw)) //nolint:errcheck
}

func truncateLogContent(raw json.RawMessage) string {
	content := string(raw)
	if len(content) > 200 {
		return content[:200] + "..."
	}
	return content
}
