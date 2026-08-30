package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEventMultiplexerEdgeCases(t *testing.T) {
	m := NewMultiplexer()
	if m.Len() != 0 {
		t.Fatalf("new multiplexer Len = %d, want 0", m.Len())
	}
	broken := NewFailFake()
	m.Add("broken", broken)
	if m.Len() != 1 {
		t.Fatalf("multiplexer Len after Add = %d, want 1", m.Len())
	}
	if _, err := m.Watch(context.Background(), nil); !errors.Is(err, ErrNoWatchers) {
		t.Fatalf("Watch with only broken provider = %v, want ErrNoWatchers", err)
	}
	m.Remove("broken")
	if m.Len() != 0 {
		t.Fatalf("multiplexer Len after Remove = %d, want 0", m.Len())
	}

	ctx, cancel := context.WithCancel(context.Background())
	mw := &MuxWatcher{ctx: ctx, cancel: cancel, ch: make(chan TaggedEvent), done: make(chan struct{})}
	cancel()
	if _, err := mw.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("MuxWatcher.Next canceled = %v, want context.Canceled", err)
	}
	mw = &MuxWatcher{ctx: context.Background(), cancel: func() {}, ch: make(chan TaggedEvent), done: make(chan struct{})}
	close(mw.done)
	if _, err := mw.Next(); err == nil || !strings.Contains(err.Error(), "watcher closed") {
		t.Fatalf("MuxWatcher.Next closed = %v, want watcher-closed error", err)
	}
	mw = &MuxWatcher{ctx: context.Background(), cancel: func() {}, ch: make(chan TaggedEvent), done: make(chan struct{})}
	close(mw.ch)
	if _, err := mw.Next(); err == nil || !strings.Contains(err.Error(), "all watchers finished") {
		t.Fatalf("MuxWatcher.Next finished = %v, want all-finished error", err)
	}

	mw = &MuxWatcher{ctx: context.Background(), cancel: func() {}, ch: make(chan TaggedEvent, 1), done: make(chan struct{})}
	mw.ch <- TaggedEvent{Event: Event{Actor: "actor"}, City: ""}
	wrapped := WrapForSSE(mw)
	e, err := wrapped.Next()
	if err != nil || e.Actor != "actor" {
		t.Fatalf("WrapForSSE empty city = (%q, %v), want unchanged actor", e.Actor, err)
	}
	if err := wrapped.Close(); err != nil {
		t.Fatalf("WrapForSSE.Close: %v", err)
	}
}

func TestEventCursorParsingEdges(t *testing.T) {
	got := ParseCursor("bad, :2,city:bad,city:,a:b:c,good:7")
	if got["good"] != 7 {
		t.Fatalf("ParseCursor valid entry = %#v", got)
	}
	if _, ok := got["bad"]; ok {
		t.Fatalf("ParseCursor accepted a part without a colon: %#v", got)
	}
	if got["city"] != 0 {
		t.Fatalf("ParseCursor invalid sequence = %d, want 0", got["city"])
	}
	if got["a:b"] != 0 {
		t.Fatalf("ParseCursor last-colon key = %#v, want zero value", got)
	}
	if got := FormatCursor(nil); got != "" {
		t.Fatalf("FormatCursor(nil) = %q, want empty", got)
	}
	if got := FormatCursor(map[string]uint64{"z": 2, "a": 1}); got != "a:1,z:2" {
		t.Fatalf("FormatCursor sorted = %q, want a:1,z:2", got)
	}
	if got := splitComma("a,,b"); len(got) != 3 || got[1] != "" {
		t.Fatalf("splitComma empty component = %#v, want [a empty b]", got)
	}
	if city, seq, ok := cutColon("a:b:c"); !ok || city != "a:b" || seq != "c" {
		t.Fatalf("cutColon last colon = (%q, %q, %v)", city, seq, ok)
	}
	if city, seq, ok := cutColon(":x"); !ok || city != "" || seq != "x" {
		t.Fatalf("cutColon leading colon = (%q, %q, %v)", city, seq, ok)
	}
	if city, seq, ok := cutColon("without-colon"); ok || city != "without-colon" || seq != "" {
		t.Fatalf("cutColon missing colon = (%q, %q, %v)", city, seq, ok)
	}
}

func TestEventReaderMalformedAndOffsetEdges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	content := "not json\n" + `{"seq":1,"type":"one"}` + "\n" + `{"seq":2,"type":"two"}` + "\r\n" + "partial"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile events: %v", err)
	}
	all, err := ReadAll(path)
	if err != nil || len(all) != 2 {
		t.Fatalf("ReadAll malformed = (%#v, %v), want two events", all, err)
	}
	if seq, err := ReadLatestSeq(path); err != nil || seq != 2 {
		t.Fatalf("ReadLatestSeq malformed = (%d, %v), want 2", seq, err)
	}
	from, offset, err := ReadFrom(path, 0)
	if err != nil || len(from) != 2 || offset <= 0 {
		t.Fatalf("ReadFrom malformed = (%#v, %d, %v)", from, offset, err)
	}
	if _, gotOffset, err := ReadFrom(path, offset); err != nil || gotOffset != offset {
		t.Fatalf("ReadFrom EOF = (%d, %v), want unchanged offset", gotOffset, err)
	}
	if _, gotOffset, err := ReadFrom(path, -1); err == nil || !strings.Contains(err.Error(), "seeking events") || gotOffset != -1 {
		t.Fatalf("ReadFrom negative offset = (%d, %v), want unchanged offset and seek error", gotOffset, err)
	}
	missing := filepath.Join(dir, "missing.jsonl")
	if _, gotOffset, err := ReadFrom(missing, 7); err != nil || gotOffset != 7 {
		t.Fatalf("ReadFrom missing nonzero offset = (%d, %v), want 7 and nil", gotOffset, err)
	}
	if _, complete := completeLineEvent(nil); complete {
		t.Fatal("completeLineEvent empty line was complete")
	}
	if _, complete := completeLineEvent([]byte("partial")); complete {
		t.Fatal("completeLineEvent partial line was complete")
	}
	if event, complete := completeLineEvent([]byte("{\"seq\":3}\r\n")); !complete || event == nil || event.Seq != 3 {
		t.Fatalf("completeLineEvent CRLF = (%#v, %v)", event, complete)
	}
	if event, complete := completeLineEvent([]byte("broken\n")); !complete || event != nil {
		t.Fatalf("completeLineEvent malformed = (%#v, %v), want nil true", event, complete)
	}

	if _, err := ReadAll(dir); err == nil || !strings.Contains(err.Error(), "scanning events") {
		t.Fatalf("ReadAll directory = %v, want scan error", err)
	}
	if _, err := ReadLatestSeq(dir); err == nil || !strings.Contains(err.Error(), "scanning events") {
		t.Fatalf("ReadLatestSeq directory = %v, want scan error", err)
	}
	if _, _, err := ReadFrom(dir, 0); err == nil || !strings.Contains(err.Error(), "scanning events") {
		t.Fatalf("ReadFrom directory = %v, want scan error", err)
	}
}

func TestEventFilterAndFakeWatcherEdges(t *testing.T) {
	t0 := time.Unix(100, 0)
	e := Event{Seq: 3, Type: "type", Actor: "actor", Ts: t0}
	for _, tc := range []struct {
		name string
		f    Filter
		want bool
	}{
		{name: "after equal", f: Filter{AfterSeq: 3}, want: false},
		{name: "after lower", f: Filter{AfterSeq: 2}, want: true},
		{name: "type mismatch", f: Filter{Type: "other"}, want: false},
		{name: "actor mismatch", f: Filter{Actor: "other"}, want: false},
		{name: "since after", f: Filter{Since: t0.Add(time.Second)}, want: false},
		{name: "since equal", f: Filter{Since: t0}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (tc.f).matches(e); got != tc.want {
				t.Fatalf("Filter.matches = %v, want %v", got, tc.want)
			}
			if got := eventMatchesFilter(e, tc.f); got != tc.want {
				t.Fatalf("eventMatchesFilter = %v, want %v", got, tc.want)
			}
		})
	}
	if got := (Filter{AfterSeq: 0}).matches(Event{}); !got {
		t.Fatalf("Filter.matches zero AfterSeq on zero event = %v, want true", got)
	}
	if got := (Filter{}).matches(Event{Ts: time.Unix(-1, 0)}); !got {
		t.Fatalf("Filter.matches zero Since before epoch = %v, want true", got)
	}

	f := NewFake()
	f.Record(e)
	w, err := f.Watch(context.Background(), 3)
	if err != nil {
		t.Fatalf("Fake.Watch: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Fake watcher Close = %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Fake watcher Close = %v", err)
	}
	if _, err := w.Next(); err == nil || !strings.Contains(err.Error(), "watcher closed") {
		t.Fatalf("Fake watcher after Close = %v, want closed error", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	w, err = f.Watch(ctx, 3)
	if err != nil {
		t.Fatalf("Fake.Watch context: %v", err)
	}
	cancel()
	if _, err := w.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fake watcher canceled = %v, want context.Canceled", err)
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer closeCancel()
	mw := &MuxWatcher{
		ctx:    closeCtx,
		cancel: func() {},
		ch:     make(chan TaggedEvent),
		done:   make(chan struct{}),
	}
	wrapped := WrapForSSE(mw)
	if err := wrapped.Close(); err != nil {
		t.Fatalf("keepalive watcher Close: %v", err)
	}
	if _, err := wrapped.Next(); err == nil || !strings.Contains(err.Error(), "watcher closed") {
		t.Fatalf("keepalive watcher error propagation = %v, want watcher closed", err)
	}
}

func TestFileRecorderErrorAndLifecycleEdges(t *testing.T) {
	var stderr bytes.Buffer
	path := filepath.Join(t.TempDir(), "events.jsonl")
	rec, err := NewFileRecorder(path, &stderr)
	if err != nil {
		t.Fatalf("NewFileRecorder: %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	rec.Record(Event{Type: "closed"})
	if stderr.Len() != 0 {
		t.Fatalf("Record after Close wrote stderr: %q", stderr.String())
	}

	var recordErr bytes.Buffer
	rec, err = NewFileRecorder(filepath.Join(t.TempDir(), "write.jsonl"), &recordErr)
	if err != nil {
		t.Fatalf("NewFileRecorder write case: %v", err)
	}
	if err := rec.state.file.Close(); err != nil {
		t.Fatalf("close recorder file: %v", err)
	}
	rec.Record(Event{Type: "write-error"})
	if !strings.Contains(recordErr.String(), "events: write") {
		t.Fatalf("write error stderr = %q, want events: write", recordErr.String())
	}
	rec.Record(Event{Type: "marshal-error", Payload: json.RawMessage("{")})
	if !strings.Contains(recordErr.String(), "events: marshal") {
		t.Fatalf("marshal error stderr = %q, want events: marshal", recordErr.String())
	}
	_ = rec.Close()

	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("file"), 0o644); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if _, err := NewFileRecorder(filepath.Join(blocker, "events.jsonl"), &stderr); err == nil || !strings.Contains(err.Error(), "creating event log directory") {
		t.Fatalf("NewFileRecorder blocked parent = %v, want directory error", err)
	}
}

func TestFileWatcherDirectLifecycleEdges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := &fileWatcher{
		path:     filepath.Join(t.TempDir(), "missing.jsonl"),
		afterSeq: 0,
		ctx:      ctx,
		poll:     time.Hour,
		done:     make(chan struct{}),
		buf:      []Event{{Seq: 1, Type: "buffered"}},
	}
	if event, found := w.popBuffered(); !found || event.Seq != 1 {
		t.Fatalf("popBuffered = (%#v, %v), want event", event, found)
	}
	if _, found := w.popBuffered(); found {
		t.Fatal("popBuffered found an empty buffer")
	}
	if err := w.readNewEvents(); err != nil {
		t.Fatalf("readNewEvents missing file: %v", err)
	}
	cancel()
	if err := w.terminalError(); !errors.Is(err, context.Canceled) {
		t.Fatalf("terminalError canceled = %v, want context.Canceled", err)
	}
	if err := w.waitForPoll(); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForPoll canceled = %v, want context.Canceled", err)
	}

	w = &fileWatcher{ctx: context.Background(), done: make(chan struct{}), poll: time.Hour}
	if err := w.Close(); err != nil {
		t.Fatalf("fileWatcher Close = %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second fileWatcher Close = %v", err)
	}
	if err := w.terminalError(); err == nil || !strings.Contains(err.Error(), "watcher closed") {
		t.Fatalf("terminalError closed = %v, want watcher closed", err)
	}
	if err := w.waitForPoll(); err == nil || !strings.Contains(err.Error(), "watcher closed") {
		t.Fatalf("waitForPoll closed = %v, want watcher closed", err)
	}
}

func TestPayloadDecodeAndRegistrySnapshotEdges(t *testing.T) {
	const eventType = "coverage.payload.decode"
	t.Cleanup(func() { removePayload(eventType) })
	RegisterPayload(eventType, samplePayload{})
	if _, registered, err := DecodePayload(eventType, json.RawMessage("{")); !registered || err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("DecodePayload malformed = (%v, %v), want registered decode error", registered, err)
	}
	snapshot := RegisteredPayloadTypes()
	if _, ok := snapshot[eventType]; !ok {
		t.Fatalf("RegisteredPayloadTypes missing %q", eventType)
	}
	delete(snapshot, eventType)
	if _, ok := LookupPayload(eventType); !ok {
		t.Fatal("mutating registry snapshot changed the registry")
	}
}
