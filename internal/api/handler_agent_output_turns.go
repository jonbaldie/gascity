package api

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/worker"
)

// entryToTurn converts a provider transcript entry to a human-readable output turn.
func entryToTurn(e *worker.TranscriptEntry) outputTurn {
	turn := outputTurn{
		Role:      e.Type,
		Timestamp: formatTurnTimestamp(e.Timestamp),
	}

	// Try plain string content (message is a JSON object with string content).
	if text := e.TextContent(); text != "" {
		turn.Text = text
		return turn
	}

	// Try structured content blocks — extract human-readable text.
	if blocks := e.ContentBlocks(); len(blocks) > 0 {
		turn.Text = joinTranscriptBlocks(blocks)
		return turn
	}

	// Claude JSONL double-encodes the message field as a JSON string
	// containing JSON. Unwrap and try again.
	turn.Text = unwrapDoubleEncoded(e.Message)
	return turn
}

func historyEntryToTurn(entry worker.HistoryEntry) outputTurn {
	turn := outputTurn{
		Role:      historyEntryRole(entry),
		Timestamp: formatHistoryTimestamp(entry.Timestamp),
	}

	if len(entry.Blocks) > 0 {
		turn.Text = joinHistoryBlocks(entry.Blocks)
		if turn.Text != "" {
			return turn
		}
	}

	if strings.TrimSpace(entry.Text) != "" {
		turn.Text = entry.Text
		return turn
	}
	if turn.Text == "" {
		turn.Text = historyRawEntryText(entry.Provenance.Raw)
	}
	return turn
}

func formatTurnTimestamp(timestamp time.Time) string {
	if timestamp.IsZero() {
		return ""
	}
	return timestamp.Format("2006-01-02T15:04:05Z07:00")
}

func formatHistoryTimestamp(timestamp *time.Time) string {
	if timestamp == nil {
		return ""
	}
	return formatTurnTimestamp(*timestamp)
}

func historyEntryRole(entry worker.HistoryEntry) string {
	if entry.Kind != "" {
		return entry.Kind
	}
	return string(entry.Actor)
}

func joinTranscriptBlocks(blocks []worker.TranscriptContentBlock) string {
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if text := transcriptBlockText(block); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func transcriptBlockText(block worker.TranscriptContentBlock) string {
	switch block.Type {
	case "text":
		return block.Text
	case "tool_use":
		if block.Name != "" {
			return "[" + block.Name + "]"
		}
	case "tool_result":
		if text := formatToolResultText(block.Content); text != "" {
			return "[result] " + text
		}
	case "thinking":
		// Redact thinking blocks — internal model reasoning should not be surfaced to the UI.
		return "[thinking]"
	}
	return ""
}

func joinHistoryBlocks(blocks []worker.HistoryBlock) string {
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if text := historyBlockText(block); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func historyBlockText(block worker.HistoryBlock) string {
	switch block.Kind {
	case worker.BlockKindText:
		return block.Text
	case worker.BlockKindToolUse:
		if block.Name != "" {
			return "[" + block.Name + "]"
		}
	case worker.BlockKindToolResult:
		if text := formatToolResultText(block.Content); text != "" {
			return "[result] " + text
		}
	case worker.BlockKindThinking:
		return "[thinking]"
	}
	return ""
}

func formatToolResultText(raw json.RawMessage) string {
	text := extractToolResultText(raw)
	if len(text) > 500 {
		return text[:500] + "…"
	}
	return text
}

func historySnapshotTurns(snapshot *worker.HistorySnapshot) ([]outputTurn, []string) {
	if snapshot == nil {
		return nil, nil
	}
	turns := make([]outputTurn, 0, len(snapshot.Entries))
	ids := make([]string, 0, len(snapshot.Entries))
	for _, entry := range snapshot.Entries {
		if !historyEntryVisibleInConversation(entry) {
			continue
		}
		turn := historyEntryToTurn(entry)
		if turn.Text == "" {
			continue
		}
		turns = append(turns, turn)
		ids = append(ids, entry.ID)
	}
	return turns, ids
}

func historyEntryVisibleInConversation(entry worker.HistoryEntry) bool {
	switch entry.Provenance.RawType {
	case "user", "assistant", "system", "result":
		return true
	}
	switch entry.Kind {
	case "user", "assistant", "system", "result":
		return true
	default:
		return false
	}
}

func historySnapshotRawMessages(snapshot *worker.HistorySnapshot) ([]json.RawMessage, []string) {
	if snapshot == nil {
		return nil, nil
	}
	rawMessages := make([]json.RawMessage, 0, len(snapshot.Entries))
	ids := make([]string, 0, len(snapshot.Entries))
	for _, entry := range snapshot.Entries {
		if len(entry.Provenance.Raw) == 0 {
			continue
		}
		rawMessages = append(rawMessages, entry.Provenance.Raw)
		ids = append(ids, entry.ID)
	}
	return rawMessages, ids
}

func historySnapshotActivity(snapshot *worker.HistorySnapshot) string {
	if snapshot == nil {
		return ""
	}
	switch snapshot.TailState.Activity {
	case worker.TailActivityIdle:
		return "idle"
	case worker.TailActivityInTurn:
		return "in-turn"
	default:
		return ""
	}
}

// extractToolResultText extracts human-readable text from a tool_result
// Content field (json.RawMessage). The content can be a plain string or
// an array of content blocks (e.g., [{type:"text", text:"..."}]).
func extractToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// Try plain string.
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return s
	}
	// Try array of content blocks.
	var blocks []worker.TranscriptContentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// unwrapDoubleEncoded handles Claude's double-encoded message format
// where the "message" field is a JSON string containing a JSON object.
// Returns the human-readable content text, or "" if not parseable.
func unwrapDoubleEncoded(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var inner string
	if err := json.Unmarshal(raw, &inner); err == nil {
		raw = []byte(inner)
	}
	var mc worker.TranscriptMessageContent
	if err := json.Unmarshal(raw, &mc); err != nil {
		return ""
	}
	return extractToolResultText(mc.Content)
}

func historyRawEntryText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var entry struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return ""
	}
	return unwrapDoubleEncoded(entry.Message)
}
