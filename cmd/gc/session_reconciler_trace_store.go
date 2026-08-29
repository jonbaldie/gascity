package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/fsys"
)

const (
	sessionReconcilerTraceMaxSegmentBytes  = 16 << 20
	sessionReconcilerTraceMaxBatches       = 512
	sessionReconcilerTraceOwnerDirPerm     = 0o700
	sessionReconcilerTraceOwnerFilePerm    = 0o600
	sessionReconcilerTraceLowSpaceMinFree  = 128 << 20
	sessionReconcilerTraceLowSpaceExitFree = 256 << 20
	sessionReconcilerTraceMaxTotalBytes    = 1 << 30
	sessionReconcilerTraceMaxAge           = 7 * 24 * time.Hour
	sessionReconcilerTracePruneInterval    = 5 * time.Minute
)

type SessionReconcilerTraceStore struct {
	mu             sync.Mutex
	cityPath       string
	rootDir        string
	stderr         io.Writer
	seq            uint64
	currentDay     string
	currentSegment int
	currentPath    string
	currentFile    *os.File
	currentBytes   int64
	currentBatches int
	disabled       bool
	lowSpace       bool
	lastPrune      time.Time
}

type sessionReconcilerTraceHead struct {
	SchemaVersion  int       `json:"schema_version"`
	Seq            uint64    `json:"seq"`
	CurrentPath    string    `json:"current_path,omitempty"`
	CurrentBytes   int64     `json:"current_bytes,omitempty"`
	CurrentBatches int       `json:"current_batches,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func newSessionReconcilerTraceStore(cityPath string, stderr io.Writer) (*SessionReconcilerTraceStore, error) {
	rootDir := filepath.Join(citylayout.RuntimeDataDir(cityPath), sessionReconcilerTraceRootDir)
	store := &SessionReconcilerTraceStore{
		cityPath: cityPath,
		rootDir:  rootDir,
		stderr:   stderr,
	}
	if err := ensureTraceRoot(store); err != nil {
		return nil, err
	}
	if ok, err := recoverTraceHead(store); err != nil {
		return nil, err
	} else if ok {
		return store, nil
	}
	if err := recoverExisting(store); err != nil {
		return nil, err
	}
	return store, nil
}

func ensureTraceRoot(s *SessionReconcilerTraceStore) error {
	if s == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(s.rootDir, sessionReconcilerTraceSegments), sessionReconcilerTraceOwnerDirPerm); err != nil {
		return fmt.Errorf("creating trace root: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(s.rootDir, sessionReconcilerTraceQuarantine), sessionReconcilerTraceOwnerDirPerm); err != nil {
		return fmt.Errorf("creating trace quarantine: %w", err)
	}
	_ = os.Chmod(s.rootDir, sessionReconcilerTraceOwnerDirPerm)
	return nil
}

func recoverExisting(s *SessionReconcilerTraceStore) error {
	paths, err := filepath.Glob(filepath.Join(s.rootDir, sessionReconcilerTraceSegments, "*", "*", "*", "*.jsonl"))
	if err != nil {
		return fmt.Errorf("glob trace segments: %w", err)
	}
	sort.Strings(paths)
	var maxSeq uint64
	for _, path := range paths {
		seq, ok := recoverTraceSegment(s, path)
		if ok && seq > maxSeq {
			maxSeq = seq
		}
	}
	s.seq = maxSeq
	if err := saveTraceHead(s); err != nil && s.stderr != nil {
		fmt.Fprintf(s.stderr, "trace: save head: %v\n", err) //nolint:errcheck
	}
	return nil
}

func recoverTraceSegment(s *SessionReconcilerTraceStore, path string) (uint64, bool) {
	seq, ok, scanErr := scanTraceSegment(path)
	if scanErr == nil {
		return seq, ok
	}
	if quarantineErr := quarantineTraceSegment(s, path, scanErr); quarantineErr != nil && s.stderr != nil {
		fmt.Fprintf(s.stderr, "trace: quarantine %s: %v\n", path, quarantineErr) //nolint:errcheck
	}
	return 0, false
}

func scanTraceSegment(path string) (maxSeq uint64, ok bool, err error) {
	_, maxSeq, err = readTraceRecordsFile(path, TraceFilter{}, true)
	if err != nil {
		return 0, false, err
	}
	return maxSeq, true, nil
}

func openTraceStoreSegment(s *SessionReconcilerTraceStore, path string, knownBytes int64, knownBatches int) error {
	if s.currentFile != nil && s.currentPath == path {
		return nil
	}
	if s.currentFile != nil {
		_ = s.currentFile.Close()
	}
	file, fi, newFile, err := openTraceSegment(path)
	if err != nil {
		return err
	}
	s.currentFile = file
	s.currentPath = path
	s.currentDay = filepath.Dir(path)
	s.currentSegment = traceSegmentIndex(path)
	s.currentBytes = fi.Size()
	s.currentBatches = segmentBatchCount(path, fi.Size(), knownBytes, knownBatches)
	if newFile {
		syncNewTraceSegment(s, path)
	}
	return nil
}

func openTraceSegment(path string) (*os.File, os.FileInfo, bool, error) {
	_, statErr := os.Stat(path)
	newFile := os.IsNotExist(statErr)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, sessionReconcilerTraceOwnerFilePerm)
	if err != nil {
		return nil, nil, false, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close() //nolint:errcheck
		return nil, nil, false, err
	}
	return file, info, newFile, nil
}

func traceSegmentIndex(path string) int {
	name := filepath.Base(path)
	if !strings.HasPrefix(name, "segment-") || !strings.HasSuffix(name, ".jsonl") {
		return 0
	}
	idx, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "segment-"), ".jsonl"))
	if err != nil {
		return 0
	}
	return idx
}

func segmentBatchCount(path string, size, knownBytes int64, knownBatches int) int {
	if knownBytes == size && knownBatches >= 0 {
		return knownBatches
	}
	return countBatchesInSegment(path)
}

func syncNewTraceSegment(s *SessionReconcilerTraceStore, path string) {
	if err := syncTraceAncestors(filepath.Dir(path), filepath.Join(s.rootDir, sessionReconcilerTraceSegments)); err != nil && s.stderr != nil {
		fmt.Fprintf(s.stderr, "trace: sync segment dir: %v\n", err) //nolint:errcheck
	}
}

func countBatchesInSegment(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close() //nolint:errcheck
	return countBatchRecords(bufio.NewReader(f))
}

func countBatchRecords(reader *bufio.Reader) int {
	count := 0
	for {
		line, eof, err := readTraceLine(reader)
		if err != nil {
			return count
		}
		if len(line) == 0 {
			if eof {
				return count
			}
			continue
		}
		trimmed := line
		if len(trimmed) == 0 {
			continue
		}
		var rec SessionReconcilerTraceRecord
		if err := json.Unmarshal(trimmed, &rec); err != nil {
			return count
		}
		if rec.RecordType == TraceRecordBatchCommit {
			count++
		}
		if eof {
			return count
		}
	}
}

func readTraceLine(reader *bufio.Reader) ([]byte, bool, error) {
	line, err := reader.ReadBytes('\n')
	if len(line) == 0 && err == io.EOF {
		return nil, true, nil
	}
	if err != nil && err != io.EOF {
		return nil, false, err
	}
	return bytes.TrimSpace(line), err == io.EOF, nil
}

func recoverTraceHead(s *SessionReconcilerTraceStore) (bool, error) {
	head, err := loadTraceHead(s)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if head.CurrentPath == "" {
		s.seq = head.Seq
		return true, nil
	}
	path := filepath.Join(s.rootDir, filepath.FromSlash(head.CurrentPath))
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if info.Size() != head.CurrentBytes {
		return false, nil
	}
	s.seq = head.Seq
	return true, nil
}

func loadTraceHead(s *SessionReconcilerTraceStore) (sessionReconcilerTraceHead, error) {
	path := filepath.Join(s.rootDir, sessionReconcilerTraceHeadFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return sessionReconcilerTraceHead{}, err
	}
	var head sessionReconcilerTraceHead
	if err := json.Unmarshal(data, &head); err != nil {
		return sessionReconcilerTraceHead{}, err
	}
	if head.SchemaVersion == 0 {
		head.SchemaVersion = sessionReconcilerTraceSchemaVersion
	}
	return head, nil
}

func saveTraceHead(s *SessionReconcilerTraceStore) error {
	if s == nil {
		return nil
	}
	head := sessionReconcilerTraceHead{
		SchemaVersion:  sessionReconcilerTraceSchemaVersion,
		Seq:            s.seq,
		CurrentBytes:   s.currentBytes,
		CurrentBatches: s.currentBatches,
		UpdatedAt:      time.Now().UTC(),
	}
	if s.currentPath != "" {
		if rel, err := filepath.Rel(s.rootDir, s.currentPath); err == nil {
			head.CurrentPath = filepath.ToSlash(rel)
		}
	}
	data, err := json.MarshalIndent(head, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.rootDir, sessionReconcilerTraceHeadFile)
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, data, sessionReconcilerTraceOwnerFilePerm); err != nil {
		return err
	}
	return os.Chmod(path, sessionReconcilerTraceOwnerFilePerm)
}

func syncTraceAncestors(dir, stop string) error {
	dir = filepath.Clean(dir)
	stop = filepath.Clean(stop)
	for {
		if err := syncDir(dir); err != nil {
			return err
		}
		if dir == stop {
			return nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close() //nolint:errcheck
	return f.Sync()
}

func currentTraceSegmentPath(s *SessionReconcilerTraceStore, now time.Time) (string, error) {
	dayDir := traceDayDir(filepath.Join(s.rootDir, sessionReconcilerTraceSegments), now)
	if err := os.MkdirAll(dayDir, sessionReconcilerTraceOwnerDirPerm); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dayDir)
	if err != nil {
		return "", err
	}
	if path, ok := currentTraceSegmentForDay(s, dayDir); ok {
		return path, nil
	}
	nextIdx := nextTraceSegmentIndex(entries) + 1
	s.currentDay = dayDir
	s.currentSegment = nextIdx
	return filepath.Join(dayDir, traceSegmentFileName(nextIdx)), nil
}

func nextTraceSegmentIndex(entries []os.DirEntry) int {
	maxIdx := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		idx := traceSegmentIndex(entry.Name())
		if idx > maxIdx {
			maxIdx = idx
		}
	}
	return maxIdx
}

func currentTraceSegmentForDay(s *SessionReconcilerTraceStore, dayDir string) (string, bool) {
	if s.currentPath == "" {
		return "", false
	}
	curDay := filepath.Base(filepath.Dir(s.currentPath))
	if filepath.Dir(filepath.Dir(s.currentPath)) == dayDir {
		return s.currentPath, true
	}
	if curDay == filepath.Base(dayDir) && s.currentDay == dayDir {
		return s.currentPath, true
	}
	return "", false
}

func (s *SessionReconcilerTraceStore) AppendBatch(records []SessionReconcilerTraceRecord, durability TraceDurabilityTier) error {
	if s == nil || len(records) == 0 || s.disabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	durability, err := prepareTraceAppend(s, now, durability)
	if err != nil {
		return err
	}
	firstSeq := s.seq + 1
	writeBuf, nextSeq, err := encodeTraceBatch(records, firstSeq, now, durability)
	if err != nil {
		return err
	}
	return finishTraceAppend(s, writeBuf, nextSeq, durability, now)
}

func prepareTraceAppend(s *SessionReconcilerTraceStore, now time.Time, durability TraceDurabilityTier) (TraceDurabilityTier, error) {
	if err := ensureTraceRoot(s); err != nil {
		return durability, err
	}
	low, _ := traceStoreLowSpace(s)
	s.lowSpace = low
	if low {
		durability = TraceDurabilityMetadata
	}
	if err := prepareTraceAppendSegment(s, now); err != nil {
		return durability, err
	}
	if s.lowSpace {
		durability = TraceDurabilityMetadata
	}
	return durability, nil
}

func prepareTraceAppendSegment(s *SessionReconcilerTraceStore, now time.Time) error {
	path, err := currentTraceSegmentPath(s, now)
	if err != nil {
		return err
	}
	if s.currentFile == nil || s.currentPath != path {
		if err := openTraceStoreSegment(s, path, -1, -1); err != nil {
			return err
		}
	}
	if traceSegmentAtCapacity(s) {
		if err := rotateTraceSegment(s, now); err != nil {
			return err
		}
	}
	return nil
}

func traceSegmentAtCapacity(s *SessionReconcilerTraceStore) bool {
	return s.currentBytes >= sessionReconcilerTraceMaxSegmentBytes || s.currentBatches >= sessionReconcilerTraceMaxBatches
}

func encodeTraceBatch(records []SessionReconcilerTraceRecord, firstSeq uint64, now time.Time, durability TraceDurabilityTier) ([]byte, uint64, error) {
	writeBuf, nextSeq, batchCRC, err := encodeTraceRecords(records, firstSeq, now)
	if err != nil {
		return nil, 0, err
	}
	commitLine, err := encodeTraceCommit(records, firstSeq, nextSeq, batchCRC, now, durability)
	if err != nil {
		return nil, 0, err
	}
	return append(writeBuf, commitLine...), nextSeq, nil
}

func encodeTraceRecords(records []SessionReconcilerTraceRecord, firstSeq uint64, now time.Time) ([]byte, uint64, uint32, error) {
	seq := firstSeq
	var batchCRC uint32
	var writeBuf []byte
	for i := range records {
		line, err := encodeTraceRecord(records[i], seq, now, i)
		if err != nil {
			return nil, 0, 0, err
		}
		writeBuf = append(writeBuf, line...)
		batchCRC = crc32.Update(batchCRC, crc32.IEEETable, bytes.TrimSpace(line))
		seq++
	}
	return writeBuf, seq, batchCRC, nil
}

func encodeTraceRecord(record SessionReconcilerTraceRecord, seq uint64, now time.Time, index int) ([]byte, error) {
	rec := cloneTraceRecord(record)
	rec.Seq = seq
	if rec.Ts.IsZero() {
		rec.Ts = now
	}
	if rec.RecordID == "" {
		rec.RecordID = stableTraceRecordID(rec.TraceID, rec.Seq, index)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

func encodeTraceCommit(records []SessionReconcilerTraceRecord, firstSeq, nextSeq uint64, batchCRC uint32, now time.Time, durability TraceDurabilityTier) ([]byte, error) {
	commit := newTraceRecord(TraceRecordBatchCommit)
	commit.TraceID = records[0].TraceID
	commit.TickID = records[0].TickID
	commit.RecordID = stableTraceRecordID(records[0].TraceID, nextSeq, len(records))
	commit.Ts = now
	commit.Seq = nextSeq
	commit.FirstSeq = firstSeq
	commit.LastSeq = nextSeq - 1
	commit.RecordCount = len(records)
	commit.DurabilityTier = durability
	commit.BatchCRC32 = batchCRC
	commit.TraceMode = TraceModeBaseline
	commit.TraceSource = TraceSourceAlwaysOn
	line, err := json.Marshal(commit)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

func finishTraceAppend(s *SessionReconcilerTraceStore, writeBuf []byte, nextSeq uint64, durability TraceDurabilityTier, now time.Time) error {
	if _, err := s.currentFile.Write(writeBuf); err != nil {
		return err
	}
	s.seq = nextSeq
	s.currentBytes += int64(len(writeBuf))
	s.currentBatches++
	syncErr := syncTraceAppend(s.currentFile, durability)
	logTraceAppendErrors(s, now)
	return syncErr
}

func syncTraceAppend(file *os.File, durability TraceDurabilityTier) error {
	if durability != TraceDurabilityDurable {
		return nil
	}
	return file.Sync()
}

func logTraceAppendErrors(s *SessionReconcilerTraceStore, now time.Time) {
	if err := saveTraceHead(s); err != nil && s.stderr != nil {
		fmt.Fprintf(s.stderr, "trace: save head: %v\n", err) //nolint:errcheck
	}
	if err := maybePruneTraceSegments(s, now); err != nil && s.stderr != nil {
		fmt.Fprintf(s.stderr, "trace: prune: %v\n", err) //nolint:errcheck
	}
}

func rotateTraceSegment(s *SessionReconcilerTraceStore, now time.Time) error {
	if s.currentFile != nil {
		_ = s.currentFile.Close()
		s.currentFile = nil
	}
	s.currentPath = ""
	s.currentBytes = 0
	s.currentBatches = 0
	path, err := currentTraceSegmentPath(s, now)
	if err != nil {
		return err
	}
	return openTraceStoreSegment(s, path, -1, -1)
}

func (s *SessionReconcilerTraceStore) LatestSeq() (uint64, error) {
	if s == nil {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq, nil
}

func (s *SessionReconcilerTraceStore) List(filter TraceFilter) ([]SessionReconcilerTraceRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ReadTraceRecords(s.rootDir, filter)
}

func quarantineTraceSegment(s *SessionReconcilerTraceStore, path string, cause error) error {
	if s == nil {
		return nil
	}
	base := filepath.Base(path)
	dest := filepath.Join(s.rootDir, sessionReconcilerTraceQuarantine, fmt.Sprintf("%s.%d", base, time.Now().UTC().UnixNano()))
	if err := os.MkdirAll(filepath.Dir(dest), sessionReconcilerTraceOwnerDirPerm); err != nil {
		return err
	}
	if err := os.Rename(path, dest); err != nil {
		return err
	}
	if s.stderr != nil {
		fmt.Fprintf(s.stderr, "trace: quarantined %s: %v\n", path, cause) //nolint:errcheck
	}
	return nil
}

func traceStoreLowSpace(s *SessionReconcilerTraceStore) (bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.rootDir, &st); err != nil {
		return false, err
	}
	free := st.Bavail * uint64(st.Bsize)
	if s.lowSpace {
		return free < sessionReconcilerTraceLowSpaceExitFree, nil
	}
	return free < sessionReconcilerTraceLowSpaceMinFree, nil
}

func (s *SessionReconcilerTraceStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentFile != nil {
		err := s.currentFile.Close()
		s.currentFile = nil
		return err
	}
	return nil
}

func pruneTraceSegments(s *SessionReconcilerTraceStore, now time.Time) error {
	if s == nil {
		return nil
	}
	paths, err := filepath.Glob(filepath.Join(s.rootDir, sessionReconcilerTraceSegments, "*", "*", "*", "*.jsonl"))
	if err != nil {
		return err
	}
	segments, totalBytes, err := collectTraceSegments(paths)
	if err != nil {
		return err
	}
	sort.SliceStable(segments, func(i, j int) bool {
		return segments[i].info.ModTime().Before(segments[j].info.ModTime())
	})
	for _, seg := range segments {
		if !shouldPruneTraceSegment(seg, totalBytes, now) || s.currentPath == seg.path {
			continue
		}
		if err := removeTraceSegment(seg.path); err != nil {
			return err
		}
		totalBytes -= seg.info.Size()
	}
	return nil
}

type traceSegmentInfo struct {
	path string
	info os.FileInfo
}

func collectTraceSegments(paths []string) ([]traceSegmentInfo, int64, error) {
	var segments []traceSegmentInfo
	var totalBytes int64
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, 0, err
		}
		segments = append(segments, traceSegmentInfo{path: path, info: info})
		totalBytes += info.Size()
	}
	return segments, totalBytes, nil
}

func shouldPruneTraceSegment(segment traceSegmentInfo, totalBytes int64, now time.Time) bool {
	tooOld := now.Sub(segment.info.ModTime()) > sessionReconcilerTraceMaxAge
	tooLarge := totalBytes > sessionReconcilerTraceMaxTotalBytes
	return tooOld || tooLarge
}

func removeTraceSegment(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func maybePruneTraceSegments(s *SessionReconcilerTraceStore, now time.Time) error {
	if s == nil {
		return nil
	}
	if !s.lastPrune.IsZero() && now.Sub(s.lastPrune) < sessionReconcilerTracePruneInterval {
		return nil
	}
	if err := pruneTraceSegments(s, now); err != nil {
		return err
	}
	s.lastPrune = now
	return nil
}

func sortTraceRecords(records []SessionReconcilerTraceRecord) {
	sort.SliceStable(records, func(i, j int) bool {
		if !records[i].Ts.Equal(records[j].Ts) {
			return records[i].Ts.Before(records[j].Ts)
		}
		if records[i].TraceID != records[j].TraceID {
			return records[i].TraceID < records[j].TraceID
		}
		if records[i].TickID != records[j].TickID {
			return records[i].TickID < records[j].TickID
		}
		if records[i].RecordType != records[j].RecordType {
			return records[i].RecordType < records[j].RecordType
		}
		if records[i].Seq != records[j].Seq {
			return records[i].Seq < records[j].Seq
		}
		return records[i].RecordID < records[j].RecordID
	})
}

func sortTraceArms(arms []TraceArm) {
	sort.SliceStable(arms, func(i, j int) bool {
		if arms[i].ScopeValue != arms[j].ScopeValue {
			return arms[i].ScopeValue < arms[j].ScopeValue
		}
		if arms[i].Source != arms[j].Source {
			return arms[i].Source < arms[j].Source
		}
		return arms[i].Level < arms[j].Level
	})
}

func ReadTraceRecords(rootDir string, filter TraceFilter) ([]SessionReconcilerTraceRecord, error) {
	segmentRoot := filepath.Join(rootDir, sessionReconcilerTraceSegments)
	paths, err := filepath.Glob(filepath.Join(segmentRoot, "*", "*", "*", "*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	paths, err = tracePathsAfter(paths, filter.SeqAfter)
	if err != nil {
		return nil, err
	}
	var records []SessionReconcilerTraceRecord
	for _, path := range paths {
		fileRecords, err := readTracePath(path, filter)
		if err != nil {
			return nil, err
		}
		records = append(records, fileRecords...)
	}
	sortTraceRecords(records)
	return records, nil
}

func tracePathsAfter(paths []string, seqAfter uint64) ([]string, error) {
	if seqAfter == 0 || len(paths) == 0 {
		return paths, nil
	}
	var filtered []string
	for i := len(paths) - 1; i >= 0; i-- {
		maxSeq, ok, err := scanTraceSegment(paths[i])
		if err != nil {
			return nil, fmt.Errorf("reading trace file %s: %w", paths[i], err)
		}
		if !ok {
			continue
		}
		if maxSeq <= seqAfter {
			break
		}
		filtered = append(filtered, paths[i])
	}
	for i, j := 0, len(filtered)-1; i < j; i, j = i+1, j-1 {
		filtered[i], filtered[j] = filtered[j], filtered[i]
	}
	return filtered, nil
}

func readTracePath(path string, filter TraceFilter) ([]SessionReconcilerTraceRecord, error) {
	fileRecords, _, err := readTraceRecordsFile(path, filter, true)
	if err != nil {
		return nil, fmt.Errorf("reading trace file %s: %w", path, err)
	}
	return fileRecords, nil
}

func readTraceRecordsFile(path string, filter TraceFilter, tolerateTail bool) ([]SessionReconcilerTraceRecord, uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close() //nolint:errcheck

	state := traceFileReadState{}
	reader := bufio.NewReader(f)
	for {
		done, err := consumeTraceFileLine(reader, &state, path, filter, tolerateTail)
		if err != nil {
			return nil, 0, err
		}
		if done {
			break
		}
	}
	return state.out, state.maxSeq, nil
}

func consumeTraceFileLine(reader *bufio.Reader, state *traceFileReadState, path string, filter TraceFilter, tolerateTail bool) (bool, error) {
	line, eof, err := readTraceLine(reader)
	if err != nil {
		return true, err
	}
	if len(line) == 0 {
		return eof, nil
	}
	rec, ok, err := parseTraceRecord(path, line, tolerateTail, eof)
	if err != nil {
		return true, err
	}
	if !ok {
		return true, nil
	}
	if err := state.consume(path, rec, filter, line); err != nil {
		return true, err
	}
	return eof, nil
}

type traceFileReadState struct {
	out          []SessionReconcilerTraceRecord
	maxSeq       uint64
	batchRecords []SessionReconcilerTraceRecord
	batchCRC     uint32
}

func parseTraceRecord(path string, line []byte, tolerateTail, eof bool) (SessionReconcilerTraceRecord, bool, error) {
	var rec SessionReconcilerTraceRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		if tolerateTail && eof {
			return rec, false, nil
		}
		return rec, false, fmt.Errorf("unmarshal trace record %s: %w", path, err)
	}
	return rec, true, nil
}

func (s *traceFileReadState) consume(path string, rec SessionReconcilerTraceRecord, filter TraceFilter, line []byte) error {
	if rec.RecordType != TraceRecordBatchCommit {
		s.batchRecords = append(s.batchRecords, rec)
		s.batchCRC = crc32.Update(s.batchCRC, crc32.IEEETable, line)
		return nil
	}
	if rec.RecordCount != len(s.batchRecords) {
		return fmt.Errorf("trace batch %s: commit record_count=%d does not match buffered records=%d", path, rec.RecordCount, len(s.batchRecords))
	}
	if rec.BatchCRC32 != s.batchCRC {
		return fmt.Errorf("trace batch %s: crc32 mismatch", path)
	}
	s.appendMatching(filter)
	if matchesTraceFilter(rec, filter) {
		s.out = append(s.out, rec)
	}
	if rec.Seq > s.maxSeq {
		s.maxSeq = rec.Seq
	}
	s.batchRecords = s.batchRecords[:0]
	s.batchCRC = 0
	return nil
}

func (s *traceFileReadState) appendMatching(filter TraceFilter) {
	for _, rec := range s.batchRecords {
		if matchesTraceFilter(rec, filter) {
			s.out = append(s.out, rec)
		}
	}
}
