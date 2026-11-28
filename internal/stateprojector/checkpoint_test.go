// Tests for checkpoint.go and the restart path in processor.go and
// service.go: a restarted projector bills exactly what one that never
// stopped would have.

package stateprojector

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const restartUUID = "a1020cdc-eee4-440a-8b0b-57c4690ae3d0"

// t0 carries nanoseconds on purpose: a checkpoint that rounded times would
// change the record ids after a restart.
var t0 = time.Date(2026, 11, 28, 10, 0, 0, 123456789, time.UTC)

func eventLine(at time.Time, newState string) string {
	return fmt.Sprintf(`{"type":"vm.state_change","timestamp":%q,"data":{"vm":%q,"new":%q}}`,
		at.Format(time.RFC3339Nano), restartUUID, newState)
}

// restartRig is one run of the projector against files in dir: the same
// wiring as New, minus the Kubernetes client.
type restartRig struct {
	svc    *Service
	out    string
	cancel context.CancelFunc
	done   chan struct{}
}

// runningRuntime is a synced runtime tracker whose ukpd started at
// startedAt.
func runningRuntime(startedAt time.Time) *runtimeTracker {
	r := newRuntimeTracker("node-1")
	r.upsert(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "rt-1", Labels: map[string]string{runtimePodLabel: runtimePodValue}},
		Spec:       corev1.PodSpec{NodeName: "node-1"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  runtimeContainer,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(startedAt)}},
		}}},
	})
	r.markSynced()
	return r
}

// startRig starts a run whose ukpd has been up for an hour, so it predates
// every checkpoint a test writes.
func startRig(t *testing.T, dir string, resolve resolver, out recordWriter) *restartRig {
	t.Helper()
	return startRigWith(t, dir, resolve, out, runningRuntime(time.Now().Add(-time.Hour)))
}

func startRigWith(t *testing.T, dir string, resolve resolver, out recordWriter, runtime *runtimeTracker) *restartRig {
	t.Helper()
	eventsPath := filepath.Join(dir, "vm-state.events")
	outPath := filepath.Join(dir, "vm-state.usage")
	if out == nil {
		out = newOutputWriter(outPath, 0, 0, &stats{})
	}
	// ukpd's sink creates the file; it already exists by the time events flow.
	f, err := os.OpenFile(eventsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	st := &stats{}
	store := newCheckpointStore(eventsPath)
	proc := newProcessor(resolve, out, store, st, false, 5*time.Minute)
	src := newTestFileSource(eventsPath, proc, st)
	svc := &Service{cfg: Config{EventsPath: eventsPath, OutputPath: outPath, NodeName: "node-1"},
		proc: proc, store: store, runtime: runtime, source: src, stats: st}
	from := svc.restore(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	r := &restartRig{svc: svc, out: outPath, cancel: cancel, done: make(chan struct{})}
	go func() { defer close(r.done); _ = src.Run(ctx, from) }()
	t.Cleanup(r.stop)
	return r
}

func (r *restartRig) stop() {
	r.cancel()
	<-r.done
}

// waitForOffset blocks until the processor's state reaches offset in the
// events file.
func (r *restartRig) waitForOffset(t *testing.T, offset int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		r.svc.proc.windows.Lock()
		got := r.svc.proc.pos.Offset
		r.svc.proc.windows.Unlock()
		if got == offset {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("processor reached offset %d, want %d", got, offset)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func attributed() *fakeResolver {
	return &fakeResolver{infos: map[string]*info{
		restartUUID: {project: "my-project", instance: "web-1", vcpuMilli: 1000, memoryBytes: 1 << 30},
	}}
}

func appendEvent(t *testing.T, path string, at time.Time, newState string) int64 {
	t.Helper()
	appendLine(t, path, eventLine(at, newState))
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// The regression this file exists for: a running instance must keep being
// billed across a projector restart, with no gap and no overlap, and with the
// attribution it had, even before the pod watch is back.
func TestRestartKeepsBillingRunningInstance(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "vm-state.events")

	first := startRig(t, dir, attributed(), nil)
	end := appendEvent(t, events, t0, "running")
	first.waitForOffset(t, end)
	first.svc.proc.flushDue(t0.Add(5 * time.Minute))
	first.stop()

	// The instance stops while no projector is running.
	end = appendEvent(t, events, t0.Add(7*time.Minute), "stopped")

	// No attribution source at all: it has to come from the checkpoint.
	second := startRig(t, dir, &fakeResolver{infos: map[string]*info{}}, nil)
	second.waitForOffset(t, end)
	if n := second.svc.proc.openWindows(); n != 0 {
		t.Fatalf("the stop event read after the restart did not close the window; %d open", n)
	}

	recs := readRecords(t, first.out)
	if len(recs) != 2 {
		t.Fatalf("expected 2 records, got %d: %+v", len(recs), recs)
	}
	wantIDs := []string{
		windowID(restartUUID, t0, t0.Add(5*time.Minute)),
		windowID(restartUUID, t0.Add(5*time.Minute), t0.Add(7*time.Minute)),
	}
	for i, r := range recs {
		if r.ID != wantIDs[i] {
			t.Errorf("record %d id = %s, want %s (span moved or lost precision)", i, r.ID, wantIDs[i])
		}
		if r.Project != "my-project" || r.Instance != "web-1" || r.VcpuMilli != 1000 {
			t.Errorf("record %d lost its attribution: %+v", i, r)
		}
	}
	if total := recs[0].DurationS + recs[1].DurationS; total != 420 {
		t.Errorf("billed %vs in total, want 420", total)
	}
}

// A window still open at the restart is flushed from where the last record
// ended, so the time the projector was down is billed once.
func TestRestartFlushContinuesFromWatermark(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "vm-state.events")

	first := startRig(t, dir, attributed(), nil)
	end := appendEvent(t, events, t0, "running")
	first.waitForOffset(t, end)
	first.svc.proc.flushDue(t0.Add(5 * time.Minute))
	first.stop()

	second := startRig(t, dir, attributed(), nil)
	second.waitForOffset(t, end)
	second.svc.proc.flushDue(t0.Add(12 * time.Minute))

	recs := readRecords(t, first.out)
	if len(recs) != 2 {
		t.Fatalf("expected 2 records, got %d: %+v", len(recs), recs)
	}
	if want := windowID(restartUUID, t0.Add(5*time.Minute), t0.Add(12*time.Minute)); recs[1].ID != want {
		t.Errorf("flush after restart = %+v, want the span from the last record's end", recs[1])
	}
}

// The guests die with ukpd, which may not write a stop for each of them. A
// restart after ukpd restarted must not keep billing them as running.
func TestRestartAfterRuntimeRestartDropsWindows(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "vm-state.events")

	first := startRig(t, dir, attributed(), nil)
	end := appendEvent(t, events, t0, "running")
	first.waitForOffset(t, end)
	first.svc.proc.flushDue(t0.Add(5 * time.Minute))
	first.stop()

	second := startRigWith(t, dir, attributed(), nil, runningRuntime(time.Now().Add(time.Second)))
	second.waitForOffset(t, end)
	if n := second.svc.proc.openWindows(); n != 0 {
		t.Fatalf("%d windows survived a ukpd restart", n)
	}
	second.svc.proc.flushDue(t0.Add(12 * time.Minute))
	if recs := readRecords(t, first.out); len(recs) != 1 {
		t.Fatalf("expected only the record from before the restart, got %+v", recs)
	}
}

// failingWriter fails every append until ok is set.
type failingWriter struct {
	next recordWriter
	ok   bool
}

func (w *failingWriter) append(recs ...record) error {
	if !w.ok {
		return errors.New("disk full")
	}
	return w.next.append(recs...)
}
func (w *failingWriter) rotateIfNeeded()      {}
func (w *failingWriter) cleanupOldRotations() {}

// A record whose append failed stays pending, survives a restart in the
// checkpoint, and is appended exactly once by the next run, while the window
// carries on from past it.
func TestPendingRecordSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "vm-state.events")
	outPath := filepath.Join(dir, "vm-state.usage")

	failing := &failingWriter{next: newOutputWriter(outPath, 0, 0, &stats{})}
	first := startRig(t, dir, attributed(), failing)
	end := appendEvent(t, events, t0, "running")
	first.waitForOffset(t, end)
	first.svc.proc.flushDue(t0.Add(5 * time.Minute))
	if n := first.svc.proc.pendingRecords(); n != 1 {
		t.Fatalf("pending records after a failed append = %d, want 1", n)
	}
	first.stop()

	second := startRig(t, dir, attributed(), nil)
	second.waitForOffset(t, end)
	if n := second.svc.proc.pendingRecords(); n != 0 {
		t.Fatalf("the restored pending record was not appended; %d pending", n)
	}
	second.svc.proc.flushDue(t0.Add(10 * time.Minute))

	recs := readRecords(t, outPath)
	if len(recs) != 2 {
		t.Fatalf("expected 2 records, got %d: %+v", len(recs), recs)
	}
	if recs[0].ID != windowID(restartUUID, t0, t0.Add(5*time.Minute)) ||
		recs[1].ID != windowID(restartUUID, t0.Add(5*time.Minute), t0.Add(10*time.Minute)) {
		t.Errorf("records do not tile the running time: %+v", recs)
	}
}

// An append that fails is retried by the next flush, without a restart.
func TestFailedAppendRetriedByNextFlush(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "vm-state.events")
	outPath := filepath.Join(dir, "vm-state.usage")

	failing := &failingWriter{next: newOutputWriter(outPath, 0, 0, &stats{})}
	rig := startRig(t, dir, attributed(), failing)
	end := appendEvent(t, events, t0, "running")
	rig.waitForOffset(t, end)
	rig.svc.proc.flushDue(t0.Add(5 * time.Minute))

	failing.ok = true
	// Not yet due for a new record; the flush only retries the pending one.
	rig.svc.proc.flushDue(t0.Add(6 * time.Minute))
	recs := readRecords(t, outPath)
	if len(recs) != 1 || recs[0].ID != windowID(restartUUID, t0, t0.Add(5*time.Minute)) {
		t.Fatalf("retried record = %+v, want the one 5m record", recs)
	}
}

// When the checkpoint cannot be saved, records are held back rather than
// appended: a restart from the older checkpoint would otherwise bill the same
// span again under a different id.
func TestCheckpointSaveFailureHoldsRecordsBack(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "vm-state.usage")
	st := &stats{}
	store := newCheckpointStore(filepath.Join(dir, "missing", "vm-state.events"))
	p := newProcessor(attributed(), newOutputWriter(outPath, 0, 0, st), store, st, false, 5*time.Minute)

	p.HandleEvent(stateChange{Timestamp: t0.Format(time.RFC3339Nano), Data: map[string]any{"vm": restartUUID, "new": "running"}}, position{})
	p.flushDue(t0.Add(5 * time.Minute))
	if _, err := os.Stat(outPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a record was appended although its checkpoint was not saved (stat err=%v)", err)
	}
	if st.checkpointErrors.Load() == 0 || p.pendingRecords() != 1 {
		t.Fatalf("checkpoint_errors=%d pending=%d, want >0 and 1", st.checkpointErrors.Load(), p.pendingRecords())
	}

	if err := os.Mkdir(filepath.Join(dir, "missing"), 0o755); err != nil {
		t.Fatal(err)
	}
	p.flushDue(t0.Add(6 * time.Minute))
	if recs := readRecords(t, outPath); len(recs) != 1 {
		t.Fatalf("held-back record not appended once the save worked: %+v", recs)
	}
}

// Before the checkpoint existed, the tailer kept only a plain offset file.
// The first run of this version starts there, with no open windows, exactly
// as every restart used to.
func TestRestoreFallsBackToLegacyOffset(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "vm-state.events")
	if err := os.WriteFile(events+".offset", []byte("42"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &stats{}
	store := newCheckpointStore(events)
	svc := &Service{cfg: Config{EventsPath: events}, store: store, stats: st,
		proc: newProcessor(attributed(), newOutputWriter(filepath.Join(dir, "out"), 0, 0, st), store, st, false, time.Minute)}
	if got := svc.restore(context.Background()); got.Offset != 42 {
		t.Errorf("restore() = %d, want the legacy offset 42", got)
	}
}

// Every save also writes the legacy offset file, so rolling back to a
// version that reads only that file does not replay the whole events file.
func TestSaveKeepsLegacyOffsetCurrent(t *testing.T) {
	events := filepath.Join(t.TempDir(), "vm-state.events")
	store := newCheckpointStore(events)
	if err := store.save(checkpoint{Events: position{Offset: 1234}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(events + ".offset")
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := strconv.Atoi(string(b)); n != 1234 {
		t.Errorf("legacy offset = %q, want 1234", b)
	}
}

func TestResumeDropsWindowsItCannotTrust(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "vm-state.events")
	if err := os.WriteFile(events, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(events)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, make([]byte, 500), 0o644); err != nil {
		t.Fatal(err)
	}
	replaced, err := os.Stat(other)
	if err != nil {
		t.Fatal(err)
	}

	savedAt := time.Date(2026, 11, 28, 12, 0, 0, 600_000_000, time.UTC)
	saved := checkpoint{
		BootID:  "boot-a",
		SavedAt: savedAt,
		Events:  positionIn(fi, 80),
		Windows: []savedWindow{{UUID: restartUUID, RunningSince: t0, ReportedUntil: t0}},
		Pending: []pendingRecord{{Record: record{ID: "x"}, Cause: "flush"}},
	}
	healthy := resumeEnv{bootID: "boot-a", events: fi, legacyOffset: 80, hasLegacy: true,
		ukpdStartedAt: savedAt.Add(-time.Hour), ukpdKnown: true}
	with := func(change func(*resumeEnv)) resumeEnv {
		env := healthy
		change(&env)
		return env
	}
	cases := []struct {
		name       string
		env        resumeEnv
		offset     int64
		wantReason string
	}{
		{"nothing changed", healthy, 80, ""},
		{"no boot id to compare", with(func(e *resumeEnv) { e.bootID = "" }), 80, ""},
		{"no offset file", with(func(e *resumeEnv) { e.hasLegacy = false }), 80, ""},
		{"offset file behind the checkpoint", with(func(e *resumeEnv) { e.legacyOffset = 40 }), 80, ""},
		{"node rebooted", with(func(e *resumeEnv) { e.bootID = "boot-b" }), 80, "node_rebooted"},
		{"ukpd start unknown", with(func(e *resumeEnv) { e.ukpdKnown = false }), 80, "runtime_unknown"},
		{"ukpd started after the save", with(func(e *resumeEnv) { e.ukpdStartedAt = savedAt.Add(time.Minute) }), 80, "runtime_restarted"},
		// The kubelet reports whole seconds.
		{"ukpd started in the second of the save", with(func(e *resumeEnv) { e.ukpdStartedAt = savedAt.Truncate(time.Second) }), 80, "runtime_restarted"},
		{"events file missing", with(func(e *resumeEnv) { e.events = nil }), 0, "events_file_missing"},
		{"events file replaced", with(func(e *resumeEnv) { e.events = replaced }), 0, "events_file_replaced"},
		{"events file truncated", with(func(e *resumeEnv) { e.events = truncatedInfo{fi, 50} }), 0, "events_file_truncated"},
		{"an earlier version ran after the save", with(func(e *resumeEnv) { e.legacyOffset = 95 }), 95, "checkpoint_stale"},
		{"rebooted and replaced", with(func(e *resumeEnv) { e.bootID = "boot-b"; e.events = replaced }), 0, "node_rebooted,events_file_replaced"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, reason := resume(saved, c.env)
			if reason != c.wantReason {
				t.Errorf("reason = %q, want %q", reason, c.wantReason)
			}
			if wantWindows := c.wantReason == ""; (len(got.Windows) == 1) != wantWindows {
				t.Errorf("windows kept = %d, want kept=%t", len(got.Windows), wantWindows)
			}
			if got.Events.Offset != c.offset {
				t.Errorf("resume offset = %d, want %d", got.Events.Offset, c.offset)
			}
			if len(got.Pending) != 1 {
				t.Errorf("pending records must always survive; got %d", len(got.Pending))
			}
		})
	}
}

// truncatedInfo is fi with a smaller size, as if the file were truncated in
// place.
type truncatedInfo struct {
	os.FileInfo
	size int64
}

func (t truncatedInfo) Size() int64 { return t.size }

func TestWaitForRuntime(t *testing.T) {
	runtimeWait = 50 * time.Millisecond
	t.Cleanup(func() { runtimeWait = 2 * time.Minute })
	started := time.Now().Add(-time.Hour).Truncate(time.Second)

	t.Run("known", func(t *testing.T) {
		svc := &Service{cfg: Config{NodeName: "node-1"}, runtime: runningRuntime(started)}
		if got, ok := svc.waitForRuntime(context.Background()); !ok || !got.Equal(started) {
			t.Errorf("waitForRuntime() = %s, %t; want %s, true", got, ok, started)
		}
	})
	t.Run("no node name", func(t *testing.T) {
		svc := &Service{runtime: runningRuntime(started)}
		if _, ok := svc.waitForRuntime(context.Background()); ok {
			t.Error("known without a node name")
		}
	})
	t.Run("never settles", func(t *testing.T) {
		svc := &Service{cfg: Config{NodeName: "node-1"}, runtime: newRuntimeTracker("node-1")}
		begin := time.Now()
		if _, ok := svc.waitForRuntime(context.Background()); ok {
			t.Error("known although the pod watch never synced")
		}
		if waited := time.Since(begin); waited > 5*time.Second {
			t.Errorf("waited %s, want about runtimeWait", waited)
		}
	})
	t.Run("context done", func(t *testing.T) {
		runtimeWait = time.Hour
		svc := &Service{cfg: Config{NodeName: "node-1"}, runtime: newRuntimeTracker("node-1")}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, ok := svc.waitForRuntime(ctx); ok {
			t.Error("known after the context ended")
		}
	})
}

// A failed checkpoint save must leave the offset file alone, so it never
// runs ahead of the checkpoint and looks like an earlier version ran.
func TestFailedSaveLeavesOffsetFileBehind(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "vm-state.events")
	store := newCheckpointStore(events)
	if err := store.save(checkpoint{Events: position{Offset: 10}}); err != nil {
		t.Fatal(err)
	}
	// A directory where the temp file should go makes the next save fail.
	if err := os.Mkdir(store.path+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.save(checkpoint{Events: position{Offset: 20}}); err == nil {
		t.Fatal("save succeeded although its temp file could not be written")
	}
	if got, _ := store.legacyOffset(); got != 10 {
		t.Errorf("offset file = %d after a failed save, want 10", got)
	}
}
