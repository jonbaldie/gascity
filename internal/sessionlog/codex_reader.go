package sessionlog

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ReadCodexFile reads a Codex JSONL session file and converts it to the
// standard Session format used by gc session logs.
//
// Codex entries use a different schema than Claude:
//   - session_meta: session initialization (skipped)
//   - event_msg: user messages, agent messages, reasoning, token counts
//   - response_item: messages, function calls, reasoning (preferred over event_msg)
//   - turn_context: per-turn configuration (skipped)
//
// Port of yepanywhere's CodexSessionReader.convertEntriesToMessages.
func ReadCodexFile(path string, _ int) (*Session, error) {
	entries, diagnostics, err := readCodexEntries(path)
	if err != nil {
		return nil, err
	}
	return &Session{ID: codexSessionID(path), Messages: convertCodexEntries(entries), Diagnostics: diagnostics}, nil
}

func readCodexEntries(path string) ([]codexEntry, SessionDiagnostics, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, SessionDiagnostics{}, err
	}
	defer f.Close() //nolint:errcheck

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 256*1024), 50*1024*1024)

	var entries []codexEntry
	var diagnostics SessionDiagnostics
	var lastNonEmptyLineMalformed bool
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var raw codexRawEntry
		if err := json.Unmarshal(line, &raw); err != nil {
			diagnostics.MalformedLineCount++
			lastNonEmptyLineMalformed = true
			continue
		}
		lastNonEmptyLineMalformed = false
		if raw.Type == "" {
			continue
		}
		entries = append(entries, codexEntry{raw: raw, line: string(line)})
	}
	if err := scanner.Err(); err != nil {
		return nil, SessionDiagnostics{}, fmt.Errorf("scanning codex session file: %w", err)
	}
	diagnostics.MalformedTail = lastNonEmptyLineMalformed
	return entries, diagnostics, nil
}

func convertCodexEntries(entries []codexEntry) []*Entry {
	conversion := codexConversion{hasResponseItemUser: codexEntriesHaveResponseItemUser(entries)}
	for _, e := range entries {
		ts, _ := time.Parse(time.RFC3339Nano, e.raw.Timestamp)
		conversion.append(codexEntryFor(e, conversion.idx, ts, conversion.hasResponseItemUser))
	}
	return conversion.messages
}

func codexEntriesHaveResponseItemUser(entries []codexEntry) bool {
	for _, entry := range entries {
		if entry.raw.Type != "response_item" {
			continue
		}
		var item codexResponseItem
		if json.Unmarshal(entry.raw.Payload, &item) == nil && item.Type == "message" && item.Role == "user" {
			return true
		}
	}
	return false
}

type codexConversion struct {
	messages            []*Entry
	idx                 int
	lastUUID            string
	hasResponseItemUser bool
}

func (c *codexConversion) append(entry *Entry) {
	if entry == nil {
		return
	}
	entry.ParentUUID = c.lastUUID
	c.lastUUID = entry.UUID
	c.messages = append(c.messages, entry)
	c.idx++
}

func codexEntryFor(entry codexEntry, idx int, ts time.Time, hasResponseItemUser bool) *Entry {
	switch entry.raw.Type {
	case "response_item":
		return convertResponseItem(entry.raw.Payload, entry.line, idx, ts)
	case "event_msg":
		return codexEventEntry(entry.raw.Payload, entry.line, idx, ts, hasResponseItemUser)
	default:
		return nil
	}
}

func codexEventEntry(payload json.RawMessage, rawLine string, idx int, ts time.Time, hasResponseItemUser bool) *Entry {
	var event codexEventMsg
	if json.Unmarshal(payload, &event) != nil {
		return nil
	}
	if hasResponseItemUser && (event.Type == "user_message" || event.Type == "agent_message") {
		return nil
	}
	uuid := fmt.Sprintf("codex-event-%d", idx)
	switch event.Type {
	case "user_message":
		return &Entry{UUID: uuid, Type: "user", Timestamp: ts, Message: mustMarshal(MessageContent{Role: "user", Content: mustMarshal(event.Message)}), Raw: json.RawMessage(rawLine)}
	case "agent_message":
		return &Entry{UUID: uuid, Type: "assistant", Timestamp: ts, Message: mustMarshal(MessageContent{Role: "assistant", Content: mustMarshal([]ContentBlock{{Type: "text", Text: event.Message}})}), Raw: json.RawMessage(rawLine)}
	case "agent_reasoning":
		return &Entry{UUID: uuid, Type: "assistant", Timestamp: ts, Message: mustMarshal(MessageContent{Role: "assistant", Content: mustMarshal([]ContentBlock{{Type: "thinking", Text: event.Text}})}), Raw: json.RawMessage(rawLine)}
	default:
		return nil
	}
}

func convertResponseItem(payload json.RawMessage, rawLine string, idx int, ts time.Time) *Entry {
	var ri codexResponseItem
	if json.Unmarshal(payload, &ri) != nil {
		return nil
	}

	uuid := fmt.Sprintf("codex-%d", idx)

	switch ri.Type {
	case "message":
		return codexMessageEntry(ri, uuid, rawLine, ts)

	case "reasoning":
		var summaryText string
		for _, s := range ri.Summary {
			summaryText += s.Text + "\n"
		}
		return &Entry{
			UUID:      uuid,
			Type:      "assistant",
			Timestamp: ts,
			Message: mustMarshal(MessageContent{
				Role:    "assistant",
				Content: mustMarshal([]ContentBlock{{Type: "thinking", Text: summaryText}}),
			}),
			Raw: json.RawMessage(rawLine),
		}

	case "function_call":
		return &Entry{
			UUID:      uuid,
			Type:      "assistant",
			Timestamp: ts,
			Message: mustMarshal(MessageContent{
				Role: "assistant",
				Content: mustMarshal([]ContentBlock{{
					Type: "tool_use",
					ID:   ri.CallID,
					Name: ri.Name,
				}}),
			}),
			Raw: json.RawMessage(rawLine),
		}

	case "function_call_output":
		return &Entry{
			UUID:      uuid,
			Type:      "tool_result",
			Timestamp: ts,
			ToolUseID: ri.CallID,
			Raw:       json.RawMessage(rawLine),
		}

	case "interaction":
		return codexInteractionEntry(ri, uuid, rawLine, ts)
	}

	return nil
}

func codexMessageEntry(ri codexResponseItem, uuid, rawLine string, ts time.Time) *Entry {
	if ri.Role == "developer" {
		return nil
	}
	var fullText string
	for _, content := range ri.Content {
		fullText += content.Text
	}
	entryType := ri.Role
	if entryType == "" {
		entryType = "assistant"
	}
	return &Entry{UUID: uuid, Type: entryType, Timestamp: ts, Message: mustMarshal(MessageContent{Role: ri.Role, Content: mustMarshal([]ContentBlock{{Type: "text", Text: fullText}})}), Raw: json.RawMessage(rawLine)}
}

func codexInteractionEntry(ri codexResponseItem, uuid, rawLine string, ts time.Time) *Entry {
	return &Entry{
		UUID:      uuid,
		Type:      "assistant",
		Timestamp: ts,
		Message: mustMarshal(MessageContent{
			Role: "assistant",
			Content: mustMarshal([]ContentBlock{{
				Type:      "interaction",
				RequestID: firstNonEmpty(ri.RequestID, ri.ID),
				Kind:      ri.Kind,
				State:     ri.State,
				Text:      ri.Text,
				Prompt:    ri.Prompt,
				Options:   append([]string(nil), ri.Options...),
				Action:    ri.Action,
				Metadata:  cloneRawJSON(ri.Metadata),
			}}),
		}),
		Raw: json.RawMessage(rawLine),
	}
}

func codexSessionID(path string) string {
	base := filepath.Base(path)
	if ext := filepath.Ext(base); ext != "" {
		base = base[:len(base)-len(ext)]
	}
	return base
}

func mustMarshal(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// Codex JSONL entry types.

type codexRawEntry struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexEntry struct {
	raw  codexRawEntry
	line string
}

type codexEventMsg struct {
	Type    string `json:"type"`    // user_message, agent_message, agent_reasoning, token_count
	Message string `json:"message"` // for user_message, agent_message
	Text    string `json:"text"`    // for agent_reasoning
}

type codexResponseItem struct {
	Type    string             `json:"type"` // message, reasoning, function_call, function_call_output, interaction
	Role    string             `json:"role,omitempty"`
	Content []codexTextContent `json:"content,omitempty"`
	Summary []codexTextContent `json:"summary,omitempty"`
	CallID  string             `json:"call_id,omitempty"`
	Name    string             `json:"name,omitempty"`
	Output  string             `json:"output,omitempty"`
	CodexInteractionFields
}

// CodexInteractionFields contains fields emitted for Codex interaction items.
type CodexInteractionFields struct {
	RequestID string          `json:"request_id,omitempty"`
	ID        string          `json:"id,omitempty"`
	Kind      string          `json:"kind,omitempty"`
	State     string          `json:"state,omitempty"`
	Text      string          `json:"text,omitempty"`
	Prompt    string          `json:"prompt,omitempty"`
	Options   []string        `json:"options,omitempty"`
	Action    string          `json:"action,omitempty"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
}

type codexTextContent struct {
	Text string `json:"text"`
}
