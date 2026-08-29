package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2/sse"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

type sessionHistoryStream struct {
	ctx             context.Context
	info            session.Info
	handle          worker.HistoryHandle
	interaction     worker.InteractionHandle
	request         worker.HistoryRequest
	sink            sessionStreamSink
	raw             bool
	lastSentID      string
	seq             uint64
	lastActivity    string
	lastPendingID   string
	lastProgress    time.Time
	sentIDs         map[string]struct{}
	currentActivity string
}

func newSessionHistoryStream(ctx context.Context, info session.Info, handle worker.HistoryHandle, interaction worker.InteractionHandle, request worker.HistoryRequest, sink sessionStreamSink, raw bool, initial *worker.HistorySnapshot) *sessionHistoryStream {
	return &sessionHistoryStream{
		ctx:             ctx,
		info:            info,
		handle:          handle,
		interaction:     interaction,
		request:         request,
		sink:            sink,
		raw:             raw,
		lastProgress:    time.Now(),
		sentIDs:         make(map[string]struct{}),
		currentActivity: historySnapshotActivity(initial),
	}
}

func (stream *sessionHistoryStream) emitSnapshot(snapshot *worker.HistorySnapshot) bool {
	if stream.raw {
		return stream.emitRawSnapshot(snapshot)
	}
	return stream.emitConversationSnapshot(snapshot)
}

func (stream *sessionHistoryStream) emitRawSnapshot(snapshot *worker.HistorySnapshot) bool {
	if snapshot == nil {
		return false
	}
	stream.currentActivity = historySnapshotActivity(snapshot)
	messages, ids := historySnapshotRawMessages(snapshot)
	emitted := false
	if len(messages) > 0 {
		toSend := selectSessionStreamEntries(messages, ids, stream.lastSentID, stream.sentIDs, " raw")
		if len(toSend) > 0 {
			stream.seq++
			if stream.sink.SendRaw(stream.seq, stream.info, toSend) {
				stream.lastProgress = time.Now()
				stream.lastPendingID = ""
				emitted = true
			}
		}
		recordSessionStreamCursor(ids, &stream.lastSentID, stream.sentIDs)
	}
	return stream.emitActivity(emitted, true)
}

func (stream *sessionHistoryStream) emitConversationSnapshot(snapshot *worker.HistorySnapshot) bool {
	if snapshot == nil {
		return false
	}
	turns, ids := historySnapshotTurns(snapshot)
	emitted := false
	if len(turns) > 0 {
		toSend := selectSessionStreamEntries(turns, ids, stream.lastSentID, stream.sentIDs, "")
		if len(toSend) > 0 {
			stream.seq++
			if stream.sink.SendTurns(stream.seq, stream.info, toSend) {
				emitted = true
			}
		}
		recordSessionStreamCursor(ids, &stream.lastSentID, stream.sentIDs)
	}
	activity := historySnapshotActivity(snapshot)
	if activity == "" || activity == stream.lastActivity {
		return emitted
	}
	stream.lastActivity = activity
	stream.seq++
	if stream.sink.SendActivity(stream.seq, activity) {
		emitted = true
	}
	return emitted
}

func (stream *sessionHistoryStream) emitActivity(emitted, markProgress bool) bool {
	if stream.currentActivity == "" || stream.currentActivity == stream.lastActivity {
		return emitted
	}
	stream.lastActivity = stream.currentActivity
	stream.seq++
	if stream.sink.SendActivity(stream.seq, stream.currentActivity) {
		if markProgress {
			stream.lastProgress = time.Now()
		}
		emitted = true
	}
	return emitted
}

func (stream *sessionHistoryStream) emitPending() bool {
	if time.Since(stream.lastProgress) < sessionStreamPendingStallTimeout.v {
		return false
	}
	if stream.interaction == nil {
		return false
	}
	pending, err := stream.interaction.Pending(stream.ctx)
	if err != nil || pending == nil {
		if stream.lastPendingID == "" {
			return false
		}
		stream.lastPendingID = ""
		activity := stream.currentActivity
		if activity == "" {
			activity = "in-turn"
		}
		stream.seq++
		return stream.sink.SendActivity(stream.seq, activity)
	}
	if pending.RequestID == stream.lastPendingID {
		return false
	}
	stream.lastPendingID = pending.RequestID
	stream.seq++
	return stream.sink.SendPending(stream.seq, pending)
}

func (stream *sessionHistoryStream) reload(watcher *logFileWatcher) bool {
	snapshot, err := stream.handle.History(worker.WithoutOperationEvents(stream.ctx), stream.request)
	emitted := false
	switch {
	case err == nil:
		emitted = stream.emitSnapshot(snapshot)
	case errors.Is(err, worker.ErrHistoryUnavailable):
	default:
		prefix := "session stream"
		if stream.raw {
			prefix += " raw"
		}
		log.Printf("%s: history reload failed for %s: %v", prefix, stream.info.ID, err)
	}
	if stream.raw {
		emitted = stream.emitPending() || emitted
	}
	if watcher != nil {
		watcher.UpdatePath(sessionStreamTranscriptPath(stream.ctx, stream.handle))
	}
	return emitted
}

func (stream *sessionHistoryStream) watcherOptions(wake <-chan struct{}) RunOpts {
	opts := RunOpts{Wake: wake}
	if stream.raw {
		opts.OnStall = stream.emitStall
		opts.StallTimeout = sessionStreamPendingStallTimeout.v
	}
	return opts
}

func (stream *sessionHistoryStream) emitStall() {
	_ = stream.emitPending()
}

func (stream *sessionHistoryStream) run(initial *worker.HistorySnapshot, logPath string, wake <-chan struct{}) {
	_ = stream.emitSnapshot(initial)
	if logPath == "" {
		runSessionStreamPolling(stream.ctx, wake, func() { _ = stream.reload(nil) }, stream.sink.Heartbeat)
		return
	}

	watcher := newLogFileWatcher(logPath)
	defer watcher.Close()
	watcher.Run(stream.ctx, func() bool { return stream.reload(watcher) }, stream.sink.Heartbeat, stream.watcherOptions(wake))
}

type sessionPeekStream struct {
	ctx                 context.Context
	info                session.Info
	peek                worker.PeekHandle
	interaction         worker.InteractionHandle
	sink                sessionStreamSink
	raw                 bool
	pendingOnError      bool
	incrementRawOnEmpty bool
	lastOutput          string
	seq                 uint64
	lastPendingID       string
}

func newSessionPeekStream(ctx context.Context, info session.Info, peek worker.PeekHandle, interaction worker.InteractionHandle, sink sessionStreamSink, raw, pendingOnError, incrementRawOnEmpty bool) *sessionPeekStream {
	return &sessionPeekStream{
		ctx:                 ctx,
		info:                info,
		peek:                peek,
		interaction:         interaction,
		sink:                sink,
		raw:                 raw,
		pendingOnError:      pendingOnError,
		incrementRawOnEmpty: incrementRawOnEmpty,
	}
}

func (stream *sessionPeekStream) emit() {
	output, err := stream.peek.Peek(stream.ctx, 100)
	if errors.Is(err, session.ErrSessionInactive) {
		return
	}
	if err != nil {
		if stream.pendingOnError {
			stream.emitPending()
		}
		return
	}
	if output == stream.lastOutput {
		stream.emitPending()
		return
	}
	stream.lastOutput = output
	if stream.raw {
		stream.emitRaw(output)
		stream.emitPending()
		return
	}
	stream.emitConversation(output)
}

func (stream *sessionPeekStream) emitRaw(output string) {
	messages := sessionStreamRawPeekMessage(output)
	if len(messages) == 0 {
		if stream.incrementRawOnEmpty {
			stream.seq++
		}
		return
	}
	stream.seq++
	_ = stream.sink.SendRaw(stream.seq, stream.info, messages)
}

func (stream *sessionPeekStream) emitConversation(output string) {
	stream.seq++
	_ = stream.sink.SendTurns(stream.seq, stream.info, peekOutputTurns(output))
}

func (stream *sessionPeekStream) emitPending() {
	if stream.interaction == nil {
		return
	}
	pending, err := stream.interaction.Pending(stream.ctx)
	if err == nil && pending != nil && pending.RequestID != stream.lastPendingID {
		stream.lastPendingID = pending.RequestID
		stream.seq++
		_ = stream.sink.SendPending(stream.seq, pending)
		return
	}
	if pending == nil && stream.lastPendingID != "" {
		stream.lastPendingID = ""
	}
}

func (stream *sessionPeekStream) run(wake <-chan struct{}) {
	stream.emit()
	runSessionStreamPolling(stream.ctx, wake, stream.emit, stream.sink.Heartbeat)
}

func (s *Server) streamSessionTranscriptHistoryRawCore(ctx context.Context, w http.ResponseWriter, info session.Info, handle sessionStreamHistoryHandle, initial *worker.HistorySnapshot, req worker.HistoryRequest) {
	stream := newSessionHistoryStream(ctx, info, handle, handle, req, httpSessionStreamSink{w: w}, true, initial)
	stream.run(initial, sessionStreamTranscriptPath(ctx, handle), s.watchSessionWorkerOperationSignals(ctx, info))
}

func (s *Server) streamSessionTranscriptHistoryCore(ctx context.Context, w http.ResponseWriter, info session.Info, handle worker.HistoryHandle, initial *worker.HistorySnapshot) {
	stream := newSessionHistoryStream(ctx, info, handle, nil, worker.HistoryRequest{}, httpSessionStreamSink{w: w}, false, initial)
	stream.run(initial, sessionStreamTranscriptPath(ctx, handle), s.watchSessionWorkerOperationSignals(ctx, info))
}

func (s *Server) streamSessionPeekRawCore(ctx context.Context, w http.ResponseWriter, info session.Info, handle sessionStreamPeekHandle) {
	stream := newSessionPeekStream(ctx, info, handle, handle, httpSessionStreamSink{w: w}, true, false, true)
	stream.run(s.watchSessionWorkerOperationSignals(ctx, info))
}

func (s *Server) streamSessionPeekCore(ctx context.Context, w http.ResponseWriter, info session.Info, handle worker.PeekHandle) {
	stream := newSessionPeekStream(ctx, info, handle, nil, httpSessionStreamSink{w: w}, false, false, false)
	stream.run(s.watchSessionWorkerOperationSignals(ctx, info))
}

func (s *Server) streamSessionTranscriptLogRawHumaCore(ctx context.Context, send sse.Sender, info session.Info, handle sessionStreamHistoryHandle, initial *worker.HistorySnapshot, req worker.HistoryRequest) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	send = cancelOnSendError(send, cancel)
	stream := newSessionHistoryStream(ctx, info, handle, handle, req, humaSessionStreamSink{send: send}, true, initial)
	stream.run(initial, sessionStreamTranscriptPath(ctx, handle), s.watchSessionWorkerOperationSignals(ctx, info))
}

func (s *Server) streamSessionTranscriptLogHumaCore(ctx context.Context, send sse.Sender, info session.Info, handle worker.HistoryHandle, initial *worker.HistorySnapshot) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	send = cancelOnSendError(send, cancel)
	stream := newSessionHistoryStream(ctx, info, handle, nil, worker.HistoryRequest{}, humaSessionStreamSink{send: send}, false, initial)
	stream.run(initial, sessionStreamTranscriptPath(ctx, handle), s.watchSessionWorkerOperationSignals(ctx, info))
}

func (s *Server) streamSessionPeekRawHumaCore(ctx context.Context, send sse.Sender, info session.Info) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	send = cancelOnSendError(send, cancel)
	handle, err := s.workerHandleForSession(s.state.CityBeadStore(), info.ID)
	if err != nil {
		return
	}
	stream := newSessionPeekStream(ctx, info, handle, handle, humaSessionStreamSink{send: send}, true, true, false)
	stream.run(s.watchSessionWorkerOperationSignals(ctx, info))
}

func (s *Server) streamSessionPeekHumaCore(ctx context.Context, send sse.Sender, info session.Info) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	send = cancelOnSendError(send, cancel)
	handle, err := s.workerHandleForSession(s.state.CityBeadStore(), info.ID)
	if err != nil {
		return
	}
	stream := newSessionPeekStream(ctx, info, handle, nil, humaSessionStreamSink{send: send}, false, false, false)
	stream.run(s.watchSessionWorkerOperationSignals(ctx, info))
}
