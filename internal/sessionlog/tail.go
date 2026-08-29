package sessionlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// TailMeta holds metadata extracted from the tail of a session file.
type TailMeta struct {
	Model        string
	ContextUsage *ContextUsage
	Activity     string // "idle", "in-turn", or "" (unknown)
	// MalformedTail is a tail-chunk heuristic. Full-file parser diagnostics
	// are authoritative for normalized history degradation.
	MalformedTail bool
}

// ContextUsage holds computed context usage data.
type ContextUsage struct {
	InputTokens   int `json:"input_tokens"`
	Percentage    int `json:"percentage"`
	ContextWindow int `json:"context_window"`
}

// tailChunkSize is how many bytes we read from the end of the file.
const tailChunkSize = 64 * 1024

// ExtractTailMeta reads the last portion of a session file to extract
// model and context usage without full DAG resolution. Returns nil (no
// error) if the file has no usable data.
func ExtractTailMeta(path string) (*TailMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // best-effort close on read-only file

	data, startsMidLine, err := readTail(f, tailChunkSize)
	if err != nil {
		return nil, err
	}

	lines := splitLines(data)
	return extractFromLines(lines, startsMidLine), nil
}

// ExtractTailMetaFromSearchPaths reads tail metadata only after verifying
// path resolves under one of the configured session-log search roots.
func ExtractTailMetaFromSearchPaths(searchPaths []string, path string) (*TailMeta, error) {
	safePath, err := validateSearchPathFile(searchPaths, path)
	if err != nil {
		return nil, err
	}
	return ExtractTailMeta(safePath)
}

func validateSearchPathFile(searchPaths []string, path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("empty session log path")
	}
	cleanPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("resolving session log path: %w", err)
	}
	for _, root := range searchPaths {
		if strings.TrimSpace(root) == "" {
			continue
		}
		cleanRoot, ok := absoluteSearchRoot(root)
		if !ok {
			continue
		}
		if pathWithinSearchRoot(cleanRoot, cleanPath) {
			return cleanPath, nil
		}
	}
	return "", fmt.Errorf("session log path is outside configured search paths")
}

func absoluteSearchRoot(root string) (string, bool) {
	path, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return "", false
	}
	return path, true
}

func pathWithinSearchRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// readTail reads the last n bytes of r (or the whole thing if smaller).
func readTail(r io.ReadSeeker, n int64) ([]byte, bool, error) {
	size, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, false, err
	}
	offset := size - n
	if offset < 0 {
		offset = 0
	}
	if _, err := r.Seek(offset, io.SeekStart); err != nil {
		return nil, false, err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, false, err
	}
	startsMidLine := false
	if offset > 0 {
		if _, err := r.Seek(offset-1, io.SeekStart); err == nil {
			var prev [1]byte
			if _, err := io.ReadFull(r, prev[:]); err == nil {
				startsMidLine = prev[0] != '\n'
			}
		}
	}
	return data, startsMidLine, nil
}

// splitLines splits data into JSONL lines. Partial lines from a mid-file
// read are tolerated — they fail json.Unmarshal silently in the caller.
func splitLines(data []byte) [][]byte {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 256*1024), 256*1024)
	var lines [][]byte
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		cp := make([]byte, len(line))
		copy(cp, line)
		lines = append(lines, cp)
	}
	return lines
}

// tailEntry is the minimal structure we decode from each JSONL line.
type tailEntry struct {
	Type    string          `json:"type"`
	Subtype string          `json:"subtype,omitempty"`
	Message json.RawMessage `json:"message"`
}

// messageStopReason extracts stop_reason from an assistant message.
type messageStopReason struct {
	StopReason string `json:"stop_reason"`
}

// InferActivity derives session activity state from a JSONL entry.
//
// Returns:
//   - "idle" — session finished its turn (end_turn stop reason or turn_duration system event)
//   - "in-turn" — session is actively processing (tool_use stop reason or user message)
//   - "" — unknown / insufficient data
func InferActivity(entryType, subtype string, message json.RawMessage) string {
	switch entryType {
	case "system":
		return systemActivity(subtype)
	case "assistant":
		return assistantActivity(message)
	case "user":
		return userActivity(message)
	}
	return ""
}

func systemActivity(subtype string) string {
	if subtype == "turn_duration" {
		return "idle"
	}
	return ""
}

func assistantActivity(message json.RawMessage) string {
	if len(message) == 0 {
		return ""
	}
	var messageStop messageStopReason
	if err := json.Unmarshal(unwrapJSONString(message), &messageStop); err != nil {
		return ""
	}
	if messageStop.StopReason == "" {
		return ""
	}
	if messageStop.StopReason == "tool_use" {
		return "in-turn"
	}
	return "idle"
}

func userActivity(message json.RawMessage) string {
	if len(message) == 0 {
		return ""
	}
	if isInterruptMessage(message) {
		return "idle"
	}
	return "in-turn"
}

// InferActivityFromEntries walks entries backwards to find the last
// activity-defining entry. This mirrors the backwards-walk in
// extractFromLines but operates on parsed Entry values (for SSE streams).
func InferActivityFromEntries(entries []*Entry) string {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i] == nil {
			continue
		}
		if act := InferActivity(entries[i].Type, entries[i].Subtype, entries[i].Message); act != "" {
			return act
		}
	}
	return ""
}

// isInterruptMessage checks if a user message is an interrupt marker.
// Claude Code writes these when the user presses Escape/Ctrl-C mid-turn.
// The session is idle afterwards (waiting at the prompt), not starting a new turn.
func isInterruptMessage(message json.RawMessage) bool {
	raw := unwrapJSONString(message)
	// Try object form: {"content": [{"text": "..."}]} or {"content": "..."}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil || len(msg.Content) == 0 {
		return false
	}
	// String content
	if msg.Content[0] == '"' {
		var s string
		if json.Unmarshal(msg.Content, &s) == nil {
			return bytes.Contains([]byte(s), []byte("[Request interrupted by user]"))
		}
	}
	// Array content: [{"type":"text","text":"..."}]
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(msg.Content, &blocks) == nil {
		for _, b := range blocks {
			if bytes.Contains([]byte(b.Text), []byte("[Request interrupted by user]")) {
				return true
			}
		}
	}
	return false
}

// unwrapJSONString handles JSONL files where the message field is stored
// as a JSON string (e.g. "message":"{\"role\":...}") rather than an
// object. If raw is a JSON string, it returns the unquoted inner bytes;
// otherwise returns raw unchanged.
func unwrapJSONString(raw json.RawMessage) json.RawMessage {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return json.RawMessage(s)
		}
	}
	return raw
}

// assistantMessage is the structure inside the "message" field for assistant entries.
type assistantMessage struct {
	Role  string `json:"role"`
	Model string `json:"model"`
	Usage *struct {
		InputTokens              int `json:"input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

// extractFromLines walks lines backwards to find model, context usage, and activity.
func extractFromLines(lines [][]byte, startsMidLine bool) *TailMeta {
	model, lastUsage, activity, malformedTail := scanTailLines(lines, startsMidLine)
	if model == "" && lastUsage == nil && activity == "" && !malformedTail {
		return nil
	}
	return buildTailMeta(model, lastUsage, activity, malformedTail)
}

func scanTailLines(lines [][]byte, startsMidLine bool) (string, *assistantMessage, string, bool) {
	var (
		model         string
		lastUsage     *assistantMessage
		activity      string
		malformedTail bool
	)

	// Walk backwards — we want the last entries.
	for i := len(lines) - 1; i >= 0; i-- {
		entry, rawMsg, msg, ok := parseTailLine(lines[i])
		if !ok {
			malformedTail = malformedTail || malformedTailLine(i, len(lines), startsMidLine)
			continue
		}
		if activity == "" {
			activity = InferActivity(entry.Type, entry.Subtype, rawMsg)
		}
		if msg != nil {
			model, lastUsage = updateTailUsage(model, lastUsage, msg)
		}
		if model != "" && lastUsage != nil && activity != "" {
			break
		}
	}
	return model, lastUsage, activity, malformedTail
}

func parseTailLine(line []byte) (tailEntry, json.RawMessage, *assistantMessage, bool) {
	var entry tailEntry
	if err := json.Unmarshal(line, &entry); err != nil {
		return tailEntry{}, nil, nil, false
	}
	rawMsg := entry.Message
	if entry.Type == "assistant" && len(rawMsg) > 0 {
		rawMsg = unwrapJSONString(rawMsg)
	}
	if entry.Type != "assistant" || len(rawMsg) == 0 {
		return entry, rawMsg, nil, true
	}
	var msg assistantMessage
	if err := json.Unmarshal(rawMsg, &msg); err != nil {
		return entry, rawMsg, nil, true
	}
	return entry, rawMsg, &msg, true
}

func malformedTailLine(index, lineCount int, startsMidLine bool) bool {
	return index == lineCount-1 && (index != 0 || !startsMidLine)
}

func updateTailUsage(model string, lastUsage, msg *assistantMessage) (string, *assistantMessage) {
	if model == "" && msg.Model != "" {
		model = msg.Model
	}
	if lastUsage == nil && msg.Usage != nil && msg.Usage.InputTokens > 0 {
		lastUsage = msg
	}
	return model, lastUsage
}

func buildTailMeta(model string, lastUsage *assistantMessage, activity string, malformedTail bool) *TailMeta {
	result := &TailMeta{Model: model, Activity: activity, MalformedTail: malformedTail}
	result.ContextUsage = tailContextUsage(model, lastUsage)
	return result
}

func tailContextUsage(model string, lastUsage *assistantMessage) *ContextUsage {
	if lastUsage == nil || lastUsage.Usage == nil {
		return nil
	}
	effectiveModel := model
	if effectiveModel == "" {
		effectiveModel = lastUsage.Model
	}
	contextWindow := ModelContextWindow(effectiveModel)
	if contextWindow <= 0 {
		return nil
	}
	totalInput := lastUsage.Usage.InputTokens + lastUsage.Usage.CacheReadInputTokens + lastUsage.Usage.CacheCreationInputTokens
	pct := totalInput * 100 / contextWindow
	if pct > 100 {
		pct = 100
	}
	return &ContextUsage{InputTokens: totalInput, Percentage: pct, ContextWindow: contextWindow}
}
