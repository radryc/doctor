package wal

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

func TestReadWriteWALCheckpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "checkpoint")
	if offset, err := readWALCheckpoint(path); err != nil || offset != 0 {
		t.Fatalf("missing checkpoint = %d, %v", offset, err)
	}
	if err := writeWALCheckpoint(path, 42); err != nil {
		t.Fatalf("writeWALCheckpoint: %v", err)
	}
	if offset, err := readWALCheckpoint(path); err != nil || offset != 42 {
		t.Fatalf("checkpoint = %d, %v", offset, err)
	}
	if err := os.WriteFile(path, []byte("not-a-number"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readWALCheckpoint(path); err == nil {
		t.Fatal("expected an invalid checkpoint error")
	}
	if err := os.WriteFile(path, []byte("-3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readWALCheckpoint(path); err == nil {
		t.Fatal("expected a negative checkpoint error")
	}
	if err := writeWALCheckpoint(filepath.Join(dir, "missing", "checkpoint"), 1); err == nil {
		t.Fatal("expected an open error for a missing parent directory")
	}
}

func TestCommitLogAppendOpenError(t *testing.T) {
	log := newCommitLog[int](filepath.Join(t.TempDir(), "missing", "wal.log"), func(int) string { return "" })
	if err := log.append("", []byte("x")); err == nil {
		t.Fatal("expected an open error")
	}
}

func TestCommitLogAppendResetsStaleCheckpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wal.log")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	log := newCommitLog[int](path, func(int) string { return "" })
	log.checkpointAt = 1000
	if err := log.append("", []byte("payload")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if log.checkpointAt != 0 {
		t.Fatalf("checkpointAt = %d, want 0", log.checkpointAt)
	}
	if offset, err := readWALCheckpoint(log.checkpoint); err != nil || offset != 0 {
		t.Fatalf("on-disk checkpoint = %d, %v", offset, err)
	}
}

func TestCommitLogWriteFrameErrorAborts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wal.log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	log := newCommitLog[int](path, func(int) string { return "" })
	log.file = file
	if err := log.append("", []byte("payload")); err == nil {
		t.Fatal("expected a write error on a closed file")
	}
	if log.file != nil {
		t.Fatal("abortWriteLocked should have cleared the file")
	}
}

func TestCommitLogRunSyncWithoutFile(t *testing.T) {
	log := newCommitLog[int](filepath.Join(t.TempDir(), "wal.log"), func(int) string { return "" })
	done := make(chan error, 1)
	log.cond = sync.NewCond(&log.mu)
	log.pending = []chan error{done}
	log.syncing = true
	log.runSync()
	if err := <-done; err == nil {
		t.Fatal("expected an error when the append log is not open")
	}
	if log.syncing {
		t.Fatal("runSync should have cleared syncing")
	}
}

func TestCommitLogReplaceWaitsForSync(t *testing.T) {
	log := newCommitLog[int](filepath.Join(t.TempDir(), "wal.log"), func(int) string { return "" })
	log.cond = sync.NewCond(&log.mu)
	log.mu.Lock()
	log.syncing = true
	log.mu.Unlock()

	go func() {
		time.Sleep(20 * time.Millisecond)
		log.mu.Lock()
		log.syncing = false
		log.cond.Broadcast()
		log.mu.Unlock()
	}()

	if err := log.replace([]string{"a"}, [][]byte{[]byte("1")}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	values, err := log.readAll()
	if err != nil || len(values) != 1 || values[0] != 1 {
		t.Fatalf("readAll = %v, %v", values, err)
	}
}

func TestCommitLogRetireBranches(t *testing.T) {
	dir := t.TempDir()
	log := newCommitLog[string](filepath.Join(dir, "wal.log"), func(v string) string { return v })
	if err := log.append("a", []byte(`"a"`)); err != nil {
		t.Fatal(err)
	}
	if err := log.append("b", []byte(`"b"`)); err != nil {
		t.Fatal(err)
	}

	// Unknown IDs keep the WAL intact.
	if err := log.retire([]string{"missing"}); err != nil {
		t.Fatalf("retire unknown: %v", err)
	}
	if log.checkpointAt != 0 {
		t.Fatalf("checkpointAt = %d after unknown retire", log.checkpointAt)
	}

	// A checkpoint beyond the earliest retained batch is clamped.
	log.mu.Lock()
	log.checkpointAt = log.offsets["b"].start
	log.mu.Unlock()
	if err := log.retire([]string{"a"}); err != nil {
		t.Fatalf("retire stale: %v", err)
	}
	if log.checkpointAt != log.offsets["b"].start {
		t.Fatalf("checkpointAt = %d, want %d", log.checkpointAt, log.offsets["b"].start)
	}

	// Retiring an already-checkpointed batch is a no-op.
	if err := log.retire([]string{"a"}); err != nil {
		t.Fatalf("retire no-op: %v", err)
	}
}

func TestCommitLogRetireCompactsPastLimit(t *testing.T) {
	dir := t.TempDir()
	log := newCommitLog[string](filepath.Join(dir, "wal.log"), func(v string) string { return v })
	log.maxRetained = 1
	for _, id := range []string{"a", "b", "c"} {
		if err := log.append(id, []byte(`"`+id+`"`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.retire([]string{"b", "c"}); err != nil {
		t.Fatalf("retire: %v", err)
	}
	values, err := log.readAll()
	if err != nil || len(values) != 2 || values[0] != "b" || values[1] != "c" {
		t.Fatalf("readAll after compaction = %v, %v", values, err)
	}
}

func TestCommitLogRetireCheckpointWriteError(t *testing.T) {
	dir := t.TempDir()
	log := newCommitLog[string](filepath.Join(dir, "wal.log"), func(v string) string { return v })
	log.checkpoint = filepath.Join(dir, "missing", "checkpoint")
	if err := log.append("a", []byte(`"a"`)); err != nil {
		t.Fatal(err)
	}
	if err := log.append("b", []byte(`"b"`)); err != nil {
		t.Fatal(err)
	}
	if err := log.retire([]string{"b"}); err == nil {
		t.Fatal("expected a checkpoint write error")
	}
}

func TestCompactFromLockedErrors(t *testing.T) {
	dir := t.TempDir()
	log := newCommitLog[string](filepath.Join(dir, "wal.log"), func(v string) string { return v })
	if err := log.compactFromLocked(0); err != nil {
		t.Fatalf("compact from zero should be a no-op: %v", err)
	}

	// Closing an open file is handled before opening the source.
	file, err := os.OpenFile(filepath.Join(dir, "other.log"), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	log.file = file
	if err := log.compactFromLocked(1); err == nil {
		t.Fatal("expected an open-source error for a missing log")
	}
	if log.file != nil {
		t.Fatal("compact should have cleared the closed file")
	}

	// A directory at the temp path makes opening the temp file fail.
	if err := os.WriteFile(log.path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(log.path+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := log.compactFromLocked(1); err == nil {
		t.Fatal("expected a temp-file open error")
	}
}

func TestCompactFromLockedCheckpointResetError(t *testing.T) {
	dir := t.TempDir()
	log := newCommitLog[string](filepath.Join(dir, "wal.log"), func(v string) string { return v })
	if err := os.WriteFile(log.path, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	log.checkpoint = filepath.Join(dir, "missing", "checkpoint")
	if err := log.compactFromLocked(2); err == nil {
		t.Fatal("expected a checkpoint reset error")
	}
}

func TestRewriteLockedOpenTempError(t *testing.T) {
	dir := t.TempDir()
	log := newCommitLog[string](filepath.Join(dir, "wal.log"), func(v string) string { return v })
	if err := os.Mkdir(log.path+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := log.replace([]string{"a"}, [][]byte{[]byte(`"a"`)}); err == nil {
		t.Fatal("expected a temp-file open error")
	}
}

func TestRewriteLockedCheckpointResetError(t *testing.T) {
	dir := t.TempDir()
	log := newCommitLog[string](filepath.Join(dir, "wal.log"), func(v string) string { return v })
	log.checkpoint = filepath.Join(dir, "missing", "checkpoint")
	if err := log.replace([]string{"a"}, [][]byte{[]byte(`"a"`)}); err == nil {
		t.Fatal("expected a checkpoint reset error")
	}
}

func TestCommitLogIterateBranches(t *testing.T) {
	dir := t.TempDir()
	log := newCommitLog[string](filepath.Join(dir, "wal.log"), func(v string) string { return v })

	// A missing log iterates as empty.
	if values, err := log.readAll(); err != nil || len(values) != 0 {
		t.Fatalf("missing readAll = %v, %v", values, err)
	}

	// A stale checkpoint is ignored rather than hiding data.
	if err := log.append("a", []byte(`"a"`)); err != nil {
		t.Fatal(err)
	}
	log.mu.Lock()
	log.checkpointAt = 1 << 20
	log.mu.Unlock()
	values, err := log.readAll()
	if err != nil || len(values) != 1 || values[0] != "a" {
		t.Fatalf("stale checkpoint readAll = %v, %v", values, err)
	}

	// Invalid JSON frames are skipped.
	log = newCommitLog[string](filepath.Join(dir, "bad.log"), func(v string) string { return v })
	if err := log.append("bad", []byte(`{not-json`)); err != nil {
		t.Fatal(err)
	}
	if values, err := log.readAll(); err != nil || len(values) != 0 {
		t.Fatalf("invalid frame readAll = %v, %v", values, err)
	}

	// A truncated payload is treated as EOF.
	truncated := filepath.Join(dir, "truncated.log")
	if err := os.WriteFile(truncated, []byte{10, 0, 0, 0, 'x'}, 0o644); err != nil {
		t.Fatal(err)
	}
	tlog := newCommitLog[string](truncated, func(v string) string { return v })
	if values, err := tlog.readAll(); err != nil || len(values) != 0 {
		t.Fatalf("truncated readAll = %v, %v", values, err)
	}

	// A yield error stops iteration and is returned.
	stopLog := newCommitLog[string](filepath.Join(dir, "stop.log"), func(v string) string { return v })
	if err := stopLog.append("a", []byte(`"a"`)); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("stop")
	if err := stopLog.iterate(func(string) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("iterate err = %v, want stop", err)
	}
}

func TestNewWALDefaultsAndErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	defaultWAL, err := New("")
	if err != nil {
		t.Fatalf("New default: %v", err)
	}
	if defaultWAL.dir != ".doctor/wal" {
		t.Fatalf("dir = %q", defaultWAL.dir)
	}

	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(filepath.Join(file, "wal")); err == nil {
		t.Fatal("expected a create-dir error")
	}
}

func TestWALStagePendingAndCommitErrors(t *testing.T) {
	missing := &WAL{dir: filepath.Join(t.TempDir(), "missing")}
	if _, err := missing.Stage(Entry{Signal: "logs"}); err == nil {
		t.Fatal("expected a write error for a missing directory")
	}
	if pending, err := missing.Pending(); err != nil || pending != nil {
		t.Fatalf("missing Pending = %v, %v", pending, err)
	}
	if got := missing.Count(); got != 0 {
		t.Fatalf("missing Count = %d", got)
	}

	dir := t.TempDir()
	w := &WAL{dir: dir}
	id, err := w.Stage(Entry{ID: "entry", Signal: "logs"})
	if err != nil || id != "entry" {
		t.Fatalf("Stage = %q, %v", id, err)
	}
	// Extra entries exercise the directory and malformed-file skip paths.
	if err := os.Mkdir(filepath.Join(dir, "nested.pending"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "broken.pending")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "invalid.pending"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	pending, err := w.Pending()
	if err != nil || len(pending) != 1 || pending[0].ID != "entry" {
		t.Fatalf("Pending = %v, %v", pending, err)
	}
	if got := w.Count(); got != 3 {
		t.Fatalf("Count = %d, want 3 pending files", got)
	}

	if err := w.Commit("entry"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := w.Commit("entry"); err != nil {
		t.Fatalf("idempotent Commit: %v", err)
	}

	// A non-directory WAL dir surfaces read and remove errors.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := &WAL{dir: file}
	if _, err := bad.Pending(); err == nil {
		t.Fatal("expected a list-dir error")
	}
	if got := bad.Count(); got != 0 {
		t.Fatalf("bad Count = %d", got)
	}
	if err := bad.Commit("entry"); err == nil {
		t.Fatal("expected a commit remove error")
	}
}

func TestBatchLogDefaultsAndErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, err := NewLogBatchLog(""); err != nil {
		t.Fatalf("NewLogBatchLog default: %v", err)
	}
	if _, err := NewMetricBatchLog(""); err != nil {
		t.Fatalf("NewMetricBatchLog default: %v", err)
	}
	if _, err := NewTraceBatchLog(""); err != nil {
		t.Fatalf("NewTraceBatchLog default: %v", err)
	}

	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	badDir := filepath.Join(file, "child")
	if _, err := NewLogBatchLog(badDir); err == nil {
		t.Fatal("expected log create-dir error")
	}
	if _, err := NewMetricBatchLog(badDir); err == nil {
		t.Fatal("expected metric create-dir error")
	}
	if _, err := NewTraceBatchLog(badDir); err == nil {
		t.Fatal("expected trace create-dir error")
	}

	missingPath := filepath.Join(t.TempDir(), "missing", "batches.log")
	logBatch := &LogBatchLog{log: newCommitLog[LogBatch](missingPath, func(b LogBatch) string { return b.ID })}
	if _, err := logBatch.Append(LogBatch{ID: "x"}); err == nil {
		t.Fatal("expected log append error")
	}
	metricBatch := &MetricBatchLog{log: newCommitLog[MetricBatch](missingPath, func(b MetricBatch) string { return b.ID })}
	if _, err := metricBatch.Append(MetricBatch{ID: "x"}); err == nil {
		t.Fatal("expected metric append error")
	}
	traceBatch := &TraceBatchLog{log: newCommitLog[TraceBatch](missingPath, func(b TraceBatch) string { return b.ID })}
	if _, err := traceBatch.Append(TraceBatch{ID: "x"}); err == nil {
		t.Fatal("expected trace append error")
	}
}

func TestMetricBatchLogReadReplaceAndMarshalError(t *testing.T) {
	log, err := NewMetricBatchLog(filepath.Join(t.TempDir(), "metrics"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(MetricBatch{
		ID:      "m1",
		Records: []segment.MetricPointRecord{{MetricName: "up"}},
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	batches, err := log.ReadAll()
	if err != nil || len(batches) != 1 || batches[0].ID != "m1" {
		t.Fatalf("ReadAll = %v, %v", batches, err)
	}
	if got := log.Count(); got != 1 {
		t.Fatalf("Count = %d", got)
	}

	replaced := []MetricBatch{
		{ID: "m2"},
		{ID: "m3"},
	}
	if err := log.Replace(replaced); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	batches, err = log.ReadAll()
	if err != nil || len(batches) != 2 || batches[0].ID != "m2" || batches[1].ID != "m3" {
		t.Fatalf("ReadAll after Replace = %v, %v", batches, err)
	}

	// An invalid Raw JSON message makes json.Marshal fail.
	bad := MetricBatch{ID: "bad", Records: []segment.MetricPointRecord{{Raw: json.RawMessage("{invalid")}}}
	if _, err := log.Append(bad); err == nil {
		t.Fatal("expected a marshal error from Append")
	}
	if err := log.Replace([]MetricBatch{bad}); err == nil {
		t.Fatal("expected a marshal error from Replace")
	}
}

func TestLogAndTraceCountAndReplace(t *testing.T) {
	log, err := NewLogBatchLog(filepath.Join(t.TempDir(), "logs"))
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Replace([]LogBatch{{ID: "a"}, {ID: "b"}}); err != nil {
		t.Fatalf("log Replace: %v", err)
	}
	if got := log.Count(); got != 2 {
		t.Fatalf("log Count = %d", got)
	}
	if err := log.Retire([]LogBatch{{ID: "a"}, {ID: "b"}}); err != nil {
		t.Fatalf("log Retire: %v", err)
	}

	trace, err := NewTraceBatchLog(filepath.Join(t.TempDir(), "traces"))
	if err != nil {
		t.Fatal(err)
	}
	if err := trace.Replace([]TraceBatch{{ID: "a"}, {ID: "b"}}); err != nil {
		t.Fatalf("trace Replace: %v", err)
	}
	if got := trace.Count(); got != 2 {
		t.Fatalf("trace Count = %d", got)
	}
	if err := trace.Retire([]TraceBatch{{ID: "a"}}); err != nil {
		t.Fatalf("trace Retire: %v", err)
	}
}

func TestCommitLogRetireWaitsForSync(t *testing.T) {
	log := newCommitLog[string](filepath.Join(t.TempDir(), "wal.log"), func(v string) string { return v })
	log.cond = sync.NewCond(&log.mu)
	log.mu.Lock()
	log.syncing = true
	log.mu.Unlock()

	go func() {
		time.Sleep(20 * time.Millisecond)
		log.mu.Lock()
		log.syncing = false
		log.cond.Broadcast()
		log.mu.Unlock()
	}()

	if err := log.retire(nil); err != nil {
		t.Fatalf("retire: %v", err)
	}
}

func TestAbortWriteLockedWithoutFile(t *testing.T) {
	log := newCommitLog[string](filepath.Join(t.TempDir(), "wal.log"), func(v string) string { return v })
	log.abortWriteLocked()
	if log.file != nil {
		t.Fatal("nil file abort should be a no-op")
	}
}

func TestWriteWALCheckpointWriteError(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("/dev/full is not available")
	}
	if err := writeWALCheckpoint("/dev/full", 7); err == nil {
		t.Fatal("expected a write error from /dev/full")
	}
}

func TestCommitLogIterateDirectory(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "wal-dir")
	if err := os.Mkdir(logPath, 0o755); err != nil {
		t.Fatal(err)
	}
	log := newCommitLog[string](logPath, func(v string) string { return v })
	if _, err := log.readAll(); err == nil {
		t.Fatal("expected a read error when the log path is a directory")
	}
}

func TestCompactFromLockedCopyError(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "wal-dir")
	if err := os.Mkdir(logPath, 0o755); err != nil {
		t.Fatal(err)
	}
	log := newCommitLog[string](logPath, func(v string) string { return v })
	if err := log.compactFromLocked(1); err == nil {
		t.Fatal("expected a copy error when the log path is a directory")
	}
}

func TestRewriteLockedRenameError(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "wal-dir")
	if err := os.Mkdir(logPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logPath, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := newCommitLog[string](logPath, func(v string) string { return v })
	if err := log.replace(nil, nil); err == nil {
		t.Fatal("expected a rename error when the destination is a directory")
	}
}

func TestMetricBatchLogRetire(t *testing.T) {
	log, err := NewMetricBatchLog(filepath.Join(t.TempDir(), "metrics"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := log.Append(MetricBatch{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.Retire([]MetricBatch{{ID: "a"}, {ID: "b"}}); err != nil {
		t.Fatalf("Retire: %v", err)
	}
}
