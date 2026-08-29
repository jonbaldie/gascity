package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2/sse"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/worker"
)

// outputStreamPollInterval controls how often the stream checks for new output.
const outputStreamPollInterval = 2 * time.Second

// handleAgentOutputStream streams agent output as SSE events.
// New turns are sent as they appear; keepalives are sent every 15s.
//
// SSE event format:
//
//	event: turn
//	data: {"turns": [...]}
func (s *Server) handleAgentOutputStream(w http.ResponseWriter, r *http.Request, name string) {
	cfg := s.state.Config()
	agentCfg, ok := findAgent(cfg, name)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "agent "+name+" not found")
		return
	}

	// Try session log streaming first, fall back to peek polling.
	transcriptState, resolveLogPath, err := s.agentOutputTranscript(name, agentCfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	provider := transcriptState.provider
	logPath := transcriptState.path

	handle := s.agentWorkerHandle(name, cfg)
	running, _ := workerHandleRunning(r.Context(), handle)

	// If no session log and agent isn't running, return 404 before committing SSE headers.
	if logPath == "" && !running {
		writeError(w, http.StatusNotFound, "not_found", "agent "+name+" not running")
		return
	}

	// Commit SSE headers. Include agent status so clients can distinguish
	// live streaming from historical replay.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	if !running {
		w.Header().Set("GC-Agent-Status", "stopped")
	}
	w.WriteHeader(http.StatusOK)
	if err := http.NewResponseController(w).Flush(); err != nil {
		_ = err
	}

	ctx := r.Context()
	workerOps := s.watchAgentWorkerOperationSignals(ctx, name, cfg)
	if logPath != "" {
		s.streamSessionLog(ctx, w, name, provider, logPath, resolveLogPath, workerOps)
	} else {
		s.streamPeekOutput(ctx, w, name, handle, workerOps)
	}
}

func (s *Server) agentOutputTranscript(name string, agentCfg config.Agent) (*agentTranscriptState, func() string, error) {
	state, err := s.resolveAgentTranscript(name, agentCfg)
	if err != nil {
		return nil, nil, err
	}
	if state.workDir == "" {
		return state, nil, nil
	}
	return state, func() string {
		resolved, err := s.resolveAgentTranscript(name, agentCfg)
		if err != nil {
			return ""
		}
		return resolved.path
	}, nil
}

type agentLogSnapshot struct {
	turns []outputTurn
	uuid  []string
}

func refreshAgentLogPath(currentPath *string, resolvePath func() string, watcher *logFileWatcher) bool {
	if resolvePath != nil {
		if resolvedPath := strings.TrimSpace(resolvePath()); resolvedPath != "" && resolvedPath != *currentPath {
			*currentPath = resolvedPath
			watcher.UpdatePath(*currentPath)
		}
	}
	return *currentPath != ""
}

func (s *Server) loadAgentLogSnapshot(path, provider string, lastSize int64) (*agentLogSnapshot, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	currentSize := info.Size()
	if currentSize == lastSize {
		return nil, currentSize, nil
	}
	factory, err := s.workerFactory(s.state.CityBeadStore())
	if err != nil {
		return nil, currentSize, err
	}
	transcript, err := factory.ReadTranscript(worker.TranscriptRequest{
		Provider:        provider,
		TranscriptPath:  path,
		TailCompactions: 1,
	})
	if err != nil {
		return nil, currentSize, err
	}
	snapshot := &agentLogSnapshot{
		turns: make([]outputTurn, 0, len(transcript.Session.Messages)),
		uuid:  make([]string, 0, len(transcript.Session.Messages)),
	}
	for _, entry := range transcript.Session.Messages {
		turn := entryToTurn(entry)
		if turn.Text == "" {
			continue
		}
		snapshot.turns = append(snapshot.turns, turn)
		snapshot.uuid = append(snapshot.uuid, entry.UUID)
	}
	return snapshot, currentSize, nil
}

func selectNewAgentTurns(snapshot *agentLogSnapshot, lastSentUUID string, sentUUIDs map[string]struct{}) []outputTurn {
	if snapshot == nil || len(snapshot.turns) == 0 {
		return nil
	}
	if lastSentUUID == "" {
		return snapshot.turns
	}
	for i, uuid := range snapshot.uuid {
		if uuid == lastSentUUID {
			return snapshot.turns[i+1:]
		}
	}
	log.Printf("agent stream: cursor %s lost, emitting only new turns", lastSentUUID)
	var toSend []outputTurn
	for i, uuid := range snapshot.uuid {
		if _, seen := sentUUIDs[uuid]; !seen {
			toSend = append(toSend, snapshot.turns[i])
		}
	}
	return toSend
}

func recordAgentLogCursor(snapshot *agentLogSnapshot, lastSentUUID *string, sentUUIDs map[string]struct{}) {
	if snapshot == nil || len(snapshot.uuid) == 0 {
		return
	}
	*lastSentUUID = snapshot.uuid[len(snapshot.uuid)-1]
	for _, uuid := range snapshot.uuid {
		sentUUIDs[uuid] = struct{}{}
	}
}

// streamSessionLog polls a session log file and emits new turns as SSE events.
// Uses file size tracking to skip re-reads when the file hasn't grown, and
// UUID-based cursor to correctly identify new turns after DAG resolution.
func (s *Server) streamSessionLog(
	ctx context.Context,
	w http.ResponseWriter,
	name, provider, logPath string,
	resolvePath func() string,
	wake <-chan struct{},
) {
	currentPath := strings.TrimSpace(logPath)
	lw := newLogFileWatcher(currentPath)
	defer lw.Close()

	var lastSize int64
	var lastSentUUID string
	var seq uint64
	sentUUIDs := make(map[string]struct{})
	lw.onReset = func() {
		lastSize = 0
		lastSentUUID = ""
		sentUUIDs = make(map[string]struct{})
	}

	readAndEmit := func() bool {
		if !refreshAgentLogPath(&currentPath, resolvePath, lw) {
			return false
		}
		snapshot, currentSize, err := s.loadAgentLogSnapshot(currentPath, provider, lastSize)
		if err != nil || snapshot == nil {
			return false
		}
		lastSize = currentSize
		toSend := selectNewAgentTurns(snapshot, lastSentUUID, sentUUIDs)
		recordAgentLogCursor(snapshot, &lastSentUUID, sentUUIDs)
		if len(toSend) == 0 {
			return false
		}
		seq++

		data, err := json.Marshal(agentOutputResponse{
			Agent:  name,
			Format: "conversation",
			Turns:  toSend,
		})
		if err != nil {
			return false
		}
		fmt.Fprintf(w, "event: turn\nid: %d\ndata: %s\n\n", seq, data) //nolint:errcheck
		if err := http.NewResponseController(w).Flush(); err != nil {
			_ = err
		}
		return true
	}

	lw.Run(ctx, readAndEmit, func() { writeSSEComment(w) }, RunOpts{Wake: wake})
}

// streamPeekOutput polls Peek() through the worker boundary and emits changes
// as SSE events.
func (s *Server) streamPeekOutput(ctx context.Context, w http.ResponseWriter, name string, handle agentPeekHandle, wake <-chan struct{}) {
	poll := time.NewTicker(outputStreamPollInterval)
	defer poll.Stop()
	keepalive := time.NewTicker(sseKeepalive)
	defer keepalive.Stop()

	var lastOutput string
	var seq uint64

	// Emit initial state immediately.
	emitAgentPeekOutput(ctx, w, name, handle, &lastOutput, &seq)

	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			emitAgentPeekOutput(ctx, w, name, handle, &lastOutput, &seq)
		case _, ok := <-wake:
			if !ok {
				wake = nil
				continue
			}
			emitAgentPeekOutput(ctx, w, name, handle, &lastOutput, &seq)
		case <-keepalive.C:
			writeSSEComment(w)
		}
	}
}

func emitAgentPeekOutput(ctx context.Context, w http.ResponseWriter, name string, handle agentPeekHandle, lastOutput *string, seq *uint64) {
	output, ok := pollAgentOutput(ctx, handle, *lastOutput)
	if !ok {
		return
	}
	*lastOutput = output
	(*seq)++
	data, err := json.Marshal(agentOutputResponse{
		Agent:  name,
		Format: "text",
		Turns:  peekOutputTurns(output),
	})
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: turn\nid: %d\ndata: %s\n\n", *seq, data) //nolint:errcheck
	if err := http.NewResponseController(w).Flush(); err != nil {
		_ = err
	}
}

func pollAgentOutput(ctx context.Context, handle agentPeekHandle, lastOutput string) (string, bool) {
	running, err := workerHandleRunning(ctx, handle)
	if err != nil || !running {
		return "", false
	}
	output, err := handle.Peek(ctx, 100)
	if err != nil || output == lastOutput {
		return "", false
	}
	return output, true
}

func peekOutputTurns(output string) []outputTurn {
	if output == "" {
		return []outputTurn{}
	}
	return []outputTurn{{Role: "output", Text: output}}
}

func (s *Server) streamSessionLogHuma(
	ctx context.Context,
	send sse.Sender,
	name, provider, logPath string,
	resolvePath func() string,
	wake <-chan struct{},
) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	send = cancelOnSendError(send, cancel)

	currentPath := strings.TrimSpace(logPath)
	lw := newLogFileWatcher(currentPath)
	defer lw.Close()

	var lastSize int64
	var lastSentUUID string
	var seq int
	sentUUIDs := make(map[string]struct{})
	lw.onReset = func() {
		lastSize = 0
		lastSentUUID = ""
		sentUUIDs = make(map[string]struct{})
	}

	readAndEmit := func() bool {
		if !refreshAgentLogPath(&currentPath, resolvePath, lw) {
			return false
		}
		snapshot, currentSize, err := s.loadAgentLogSnapshot(currentPath, provider, lastSize)
		if err != nil || snapshot == nil {
			return false
		}
		lastSize = currentSize
		toSend := selectNewAgentTurns(snapshot, lastSentUUID, sentUUIDs)
		recordAgentLogCursor(snapshot, &lastSentUUID, sentUUIDs)
		if len(toSend) == 0 {
			return false
		}
		seq++
		_ = send(sse.Message{ID: seq, Data: agentOutputResponse{
			Agent:  name,
			Format: "conversation",
			Turns:  toSend,
		}})
		return true
	}

	lw.Run(ctx, readAndEmit, func() {
		_ = send.Data(HeartbeatEvent{Timestamp: time.Now().UTC().Format(time.RFC3339)})
	}, RunOpts{Wake: wake})
}

func (s *Server) streamPeekOutputHuma(ctx context.Context, send sse.Sender, name string, handle agentPeekHandle, wake <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	send = cancelOnSendError(send, cancel)

	poll := time.NewTicker(outputStreamPollInterval)
	defer poll.Stop()
	keepalive := time.NewTicker(sseKeepalive)
	defer keepalive.Stop()

	var lastOutput string
	var seq int

	emitPeek := func() {
		output, ok := pollAgentOutput(ctx, handle, lastOutput)
		if !ok {
			return
		}
		lastOutput = output
		seq++

		turns := peekOutputTurns(output)
		_ = send(sse.Message{ID: seq, Data: agentOutputResponse{
			Agent:  name,
			Format: "text",
			Turns:  turns,
		}})
	}

	emitPeek()

	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			emitPeek()
		case _, ok := <-wake:
			if !ok {
				wake = nil
				continue
			}
			emitPeek()
		case <-keepalive.C:
			_ = send.Data(HeartbeatEvent{Timestamp: time.Now().UTC().Format(time.RFC3339)})
		}
	}
}
