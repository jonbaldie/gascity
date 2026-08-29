package events

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// FileRecorder appends events to a JSONL file. It uses O_APPEND for
// cross-process safety and a mutex for in-process serialization.
// Recording errors are written to stderr and never returned.
//
// FileRecorder implements [Provider] — it can both record and read events.
type FileRecorder struct {
	state fileRecorderState
}

type fileRecorderState struct {
	mu     sync.Mutex
	path   string
	file   *os.File
	seq    uint64
	stderr io.Writer
	closed bool
}

// NewFileRecorder opens (or creates) the event log at path. It scans any
// existing file to find the maximum sequence number so new events continue
// monotonically. Parent directories are created as needed.
func NewFileRecorder(path string, stderr io.Writer) (*FileRecorder, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating event log directory: %w", err)
	}

	// Scan existing file for max seq before opening for append.
	var maxSeq uint64
	if f, err := os.Open(path); err == nil {
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // handle lines up to 1MB
		for scanner.Scan() {
			var e Event
			if json.Unmarshal(scanner.Bytes(), &e) == nil && e.Seq > maxSeq {
				maxSeq = e.Seq
			}
		}
		if err := scanner.Err(); err != nil {
			f.Close() //nolint:errcheck // closing after scan error
			return nil, fmt.Errorf("scanning event log: %w", err)
		}
		f.Close() //nolint:errcheck // read-only scan
	}

	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening event log: %w", err)
	}

	return &FileRecorder{
		state: fileRecorderState{
			path:   path,
			file:   file,
			seq:    maxSeq,
			stderr: stderr,
		},
	}, nil
}

// Record appends an event to the log. It auto-fills Seq and Ts (if zero).
// Errors are written to stderr — never returned.
func (r *FileRecorder) Record(e Event) {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()

	if r.state.closed {
		return
	}

	r.state.seq++
	e.Seq = r.state.seq
	if e.Ts.IsZero() {
		e.Ts = time.Now()
	}

	data, err := json.Marshal(e)
	if err != nil {
		fmt.Fprintf(r.state.stderr, "events: marshal: %v\n", err) //nolint:errcheck // best-effort stderr
		return
	}
	data = append(data, '\n')
	if _, err := r.state.file.Write(data); err != nil {
		fmt.Fprintf(r.state.stderr, "events: write: %v\n", err) //nolint:errcheck // best-effort stderr
	}
}

// List returns events matching the filter from the underlying file.
func (r *FileRecorder) List(filter Filter) ([]Event, error) {
	return ReadFiltered(r.state.path, filter)
}

// LatestSeq returns the highest sequence number in the event log.
func (r *FileRecorder) LatestSeq() (uint64, error) {
	r.state.mu.Lock()
	seq := r.state.seq
	r.state.mu.Unlock()
	return seq, nil
}

// Watch returns a Watcher that polls the event file for new events.
func (r *FileRecorder) Watch(ctx context.Context, afterSeq uint64) (Watcher, error) {
	return &fileWatcher{
		path:     r.state.path,
		afterSeq: afterSeq,
		ctx:      ctx,
		poll:     250 * time.Millisecond,
		done:     make(chan struct{}),
	}, nil
}

// Close closes the underlying file. It is safe to call multiple times;
// subsequent calls after the first return nil.
func (r *FileRecorder) Close() error {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	if r.state.closed {
		return nil
	}
	r.state.closed = true
	return r.state.file.Close()
}

// fileWatcher polls a JSONL file for new events.
type fileWatcher struct {
	path      string
	afterSeq  uint64
	ctx       context.Context
	poll      time.Duration
	offset    int64
	buf       []Event // buffered events from last poll
	done      chan struct{}
	closeOnce sync.Once
}

// Next blocks until the next event is available or the context is canceled.
func (w *fileWatcher) Next() (Event, error) {
	for {
		if event, found := w.popBuffered(); found {
			return event, nil
		}
		if err := w.terminalError(); err != nil {
			return Event{}, err
		}
		if err := w.readNewEvents(); err != nil {
			return Event{}, err
		}
		if len(w.buf) > 0 {
			continue // drain buffer on next iteration
		}
		if err := w.waitForPoll(); err != nil {
			return Event{}, err
		}
	}
}

func (w *fileWatcher) popBuffered() (Event, bool) {
	if len(w.buf) == 0 {
		return Event{}, false
	}
	event := w.buf[0]
	w.buf = w.buf[1:]
	return event, true
}

func (w *fileWatcher) terminalError() error {
	select {
	case <-w.ctx.Done():
		return w.ctx.Err()
	case <-w.done:
		return fmt.Errorf("watcher closed")
	default:
		return nil
	}
}

func (w *fileWatcher) readNewEvents() error {
	events, offset, err := ReadFrom(w.path, w.offset)
	if err != nil {
		return err
	}
	w.offset = offset
	for _, event := range events {
		if event.Seq > w.afterSeq {
			w.afterSeq = event.Seq
			w.buf = append(w.buf, event)
		}
	}
	return nil
}

func (w *fileWatcher) waitForPoll() error {
	select {
	case <-w.ctx.Done():
		return w.ctx.Err()
	case <-w.done:
		return fmt.Errorf("watcher closed")
	case <-time.After(w.poll):
		return nil
	}
}

// Close unblocks any pending Next call.
func (w *fileWatcher) Close() error {
	w.closeOnce.Do(func() { close(w.done) })
	return nil
}
