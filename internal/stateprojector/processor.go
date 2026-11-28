// This file is the core state machine: it turns each vm.state_change event
// into an open/close window transition, resolves attribution, and drives
// the periodic flush that reports long-running instances incrementally.

package stateprojector

import (
	"context"
	"log"
	"sort"
	"time"
)

// flushSkipTolerance absorbs sub-interval ticker jitter: time.Ticker isn't
// perfectly periodic under scheduler/GC pressure, so a tick can land a few
// microseconds short of a full interval since the last flush. Without this,
// that's enough for the skip check below to defer the window a whole extra
// cycle, doubling its reported duration for one record. Doesn't change what
// gets billed -- emitWindow's duration is always reportedUntil to the real
// "now" regardless of this tolerance; it only affects whether a window
// flushes this cycle or the next.
const flushSkipTolerance = 1 * time.Second

// pendingAlertThreshold is how many unwritten records make the write error
// an alert: at a 5m flush interval it is hours of usage for a busy node.
const pendingAlertThreshold = 1000

// flushSkipThreshold is how much of the interval must have elapsed before a
// window is due for a flush. Caps the tolerance at 10% of the interval so it
// can never reach or exceed the interval itself for a very short one (e.g. a
// test using a sub-second flush-interval) -- that would degenerate into
// flushing on every tick regardless of elapsed time.
func flushSkipThreshold(interval time.Duration) time.Duration {
	tolerance := flushSkipTolerance
	if maxTolerance := interval / 10; tolerance > maxTolerance {
		tolerance = maxTolerance
	}
	return interval - tolerance
}

// resolver maps an instance uuid to its identity/resources. Satisfied by
// *podIndex; kept as an interface so processor doesn't depend on how
// attribution is actually looked up (k8s-backed today, a fake in tests).
type resolver interface {
	resolve(uuid string) (*info, string)
}

// recordWriter appends usage records and owns output-file rotation.
// Satisfied by *outputWriter.
type recordWriter interface {
	append(recs ...record) error
	rotateIfNeeded()
	cleanupOldRotations()
}

// processor turns vm.state_change events into windowed, attributed usage
// records. It implements eventHandler, so any eventSource (socket today, a
// tailed file later) can drive it without either side depending on the other.
//
// Its state survives a restart through a checkpoint (checkpoint.go): every
// change is saved there before the records it produces are appended, so a
// restarted projector carries on as if it had never stopped.
type processor struct {
	windows  *windowStore
	resolve  resolver
	out      recordWriter
	store    *checkpointStore // nil keeps no checkpoint
	stats    *stats
	debug    bool
	interval time.Duration

	// runtime reports whether ukpd on this node runs and when it last
	// started. nil skips the ukpd restart checks.
	runtime func() (runtimeStatus, time.Time)

	// Guarded by the windows lock, like the windows themselves.
	pos     position        // how far into the events file the windows reach
	pending []pendingRecord // accounted for, not yet appended
}

func newProcessor(resolve resolver, out recordWriter, store *checkpointStore, stats *stats, debug bool, flushInterval time.Duration) *processor {
	return &processor{
		windows:  newWindowStore(),
		resolve:  resolve,
		out:      out,
		store:    store,
		stats:    stats,
		debug:    debug,
		interval: flushInterval,
	}
}

func (p *processor) debugf(format string, args ...any) {
	if p.debug {
		log.Printf(format, args...)
	}
}

func (p *processor) openWindows() int {
	p.windows.Lock()
	defer p.windows.Unlock()
	return p.windows.len()
}

func (p *processor) pendingRecords() int {
	p.windows.Lock()
	defer p.windows.Unlock()
	return len(p.pending)
}

// HandleEvent implements eventHandler. at is the events-file position just
// past this event, recorded with the state the event produces, so a
// checkpoint taken at any moment pairs the windows with exactly the events
// they include.
func (p *processor) HandleEvent(ev stateChange, at position) {
	p.windows.Lock()
	defer p.windows.Unlock()
	p.pos = at

	if ev.Type != "" && ev.Type != "vm.state_change" {
		p.stats.eventsWrongTyp.Add(1)
		p.debugf("event ignored reason=wrong_type type=%q", ev.Type)
		return
	}
	ts := parseTime(ev.Timestamp)
	if ts.IsZero() {
		ts = time.Now().UTC()
		p.debugf("event warn=unparseable_timestamp raw_timestamp=%q using=now", ev.Timestamp)
	}
	uuid, oldState, newState := extractTransition(ev)
	if uuid == "" {
		// Logged loudly with the payload: if the vendor renames its uuid
		// field this is the only signal, and it silently stops all billing.
		p.stats.noUUID.Add(1)
		log.Printf("event dropped reason=no_uuid raw=%s", truncate(ev.raw(), 512))
		return
	}
	if newState == "" {
		// An unparseable new state tells us nothing about whether the
		// instance is consuming, so leave any open window alone.
		p.stats.noState.Add(1)
		log.Printf("event dropped reason=no_new_state uuid=%s raw=%s", uuid, truncate(ev.raw(), 512))
		return
	}
	enteredOn := newState == onState

	// An event from the current ukpd means every event of an older one has
	// been read, so the windows its guests left behind can be settled first.
	if status, started := p.runtimeState(); status == runtimeUp && !ts.Before(started) {
		p.sweepRuntimeLocked(started)
	}

	if enteredOn {
		w, created := p.windows.getOrOpen(uuid, ts)
		if !created {
			if ts.After(w.confirmedAt) {
				w.confirmedAt = ts
			}
			p.debugf("event noop reason=already_running uuid=%s prev=%q new=%q running_since=%s",
				uuid, oldState, newState, w.runningSince.Format(time.RFC3339))
			return
		}
		p.stats.windowsOpened.Add(1)
		log.Printf("window opened uuid=%s prev=%q new=%q at=%s open_windows=%d",
			uuid, oldState, newState, ts.Format(time.RFC3339), p.windows.len())
		// A window anchored well behind wall clock (a replayed/buffered
		// event) will be flushed against time.Now(), so the first flush
		// bills the whole gap.
		if skew := time.Since(ts); skew > maxEventSkew {
			p.stats.staleEvents.Add(1)
			log.Printf("window WARN=stale_open uuid=%s event_time=%s skew=%s "+
				"(first flush will bill the gap to wall clock)", uuid, ts.Format(time.RFC3339), skew.Round(time.Second))
		}
		// Resolve now, while the VM is guaranteed to be running — see
		// resolveWindow's comment for why this can't wait until close/flush.
		p.resolveWindow(w)
		return
	}

	w, ok := p.windows.get(uuid)
	if !ok {
		p.debugf("event noop reason=not_running uuid=%s prev=%q new=%q", uuid, oldState, newState)
		return
	}
	// Any non-running state closes the window. The open window — not the
	// event's old-state field — is the authority on whether we were
	// running, so a missing/renamed "prev" cannot strand a window open.
	p.emitWindow(w, ts, "close")
	p.windows.delete(uuid)
	p.stats.windowsClosed.Add(1)
	log.Printf("window closed uuid=%s prev=%q new=%q running_since=%s total_s=%.1f records=%d open_windows=%d",
		uuid, oldState, newState, w.runningSince.Format(time.RFC3339), ts.Sub(w.runningSince).Seconds(), w.records, p.windows.len())
}

// Commit implements eventHandler: every event before at has been handled,
// so the state is saved with that position and the records it produced are
// appended.
func (p *processor) Commit(at position) {
	p.windows.Lock()
	defer p.windows.Unlock()
	p.pos = at
	p.persistLocked()
}

// periodicFlush incrementally reports open running windows so a long-running
// instance bills continuously.
//
// Time bases: a window's start comes from the event's own timestamp, while
// the flush end comes from wall clock. These normally agree (ukpd shares
// this node's clock), but a replayed event anchors a window in the past and
// the next flush then bills start -> now in one record — see the
// "stale_open"/"overbilled" logs for both ends of that hazard.
func (p *processor) periodicFlush(ctx context.Context) {
	tick := time.NewTicker(p.interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p.flushDue(time.Now().UTC())
			p.out.cleanupOldRotations()
		}
	}
}

// flushDue reports every window that has gone a flush interval without a
// record, up to now, and retries records an earlier append failed to write.
func (p *processor) flushDue(now time.Time) {
	p.windows.Lock()
	defer p.windows.Unlock()
	swept := false
	status, started := p.runtimeState()
	// The tailer reads a new line within its poll interval, so by now every
	// event an older ukpd wrote before the current one started has been read.
	if status == runtimeUp && now.Sub(started) >= runtimeSettle {
		swept = p.sweepRuntimeLocked(started)
	}
	var flushed, skipped int
	threshold := flushSkipThreshold(p.interval)
	// Every guest died with ukpd. Billing the open windows up to now would
	// bill the outage, so they wait until ukpd has run long enough for the
	// sweep above to settle them.
	held := status == runtimeDown || (status == runtimeUp && now.Sub(started) < runtimeSettle)
	if held && p.windows.len() > 0 {
		skipped = p.windows.len()
		if status == runtimeDown {
			// Loud, because a wrong node name looks the same.
			log.Printf("window ALERT=runtime_down open_windows=%d (ukpd is not running on this node; flushes wait until it is)", p.windows.len())
		}
	}
	for _, w := range p.windows.all() {
		if held {
			break
		}
		if now.Sub(w.reportedUntil) < threshold {
			skipped++
			continue
		}
		p.emitWindow(w, now, "flush")
		flushed++
	}
	if swept || flushed > 0 || len(p.pending) > 0 {
		p.persistLocked()
	}
	if open := p.windows.len(); open > 0 {
		p.debugf("window flush_cycle open=%d flushed=%d skipped=%d", open, flushed, skipped)
	}
}

// runtimeSettle is how long after ukpd started a flush waits before it
// settles the windows of an older ukpd: well past the tailer's poll
// interval, and past the second the kubelet rounds the start time to.
const runtimeSettle = 5 * time.Second

func (p *processor) runtimeState() (runtimeStatus, time.Time) {
	if p.runtime == nil {
		return runtimeUnknown, time.Time{}
	}
	return p.runtime()
}

// sweepRuntimeLocked settles the windows ukpd's last restart left behind.
// Every guest is a child of ukpd and dies with it, and ukpd may not write a
// stop event for each one. A window that began before ukpd last started
// belongs to a guest that died then:
//
//   - If ukpd has reported it running since, the window starts over at that
//     report, so the outage is not billed. A flush may already have billed
//     past that report, while the restart was not known yet; the window then
//     continues from the end of that record, so nothing is billed twice.
//   - Otherwise the window is dropped, and the instance is billed again from
//     its next running event.
//
// Either way, the time between the window's last record and the guest's
// death is not billed. The kubelet reports the start to the second, so an
// event in that second counts as the new ukpd's. That misreads only an event
// the old ukpd wrote in its last second when the new one started within the
// same second; reading it the other way would drop guests the new ukpd boots
// in its first second. Reports whether anything changed. Caller holds the
// windows lock.
func (p *processor) sweepRuntimeLocked(started time.Time) bool {
	var dropped, restarted int
	for _, w := range p.windows.all() {
		if !w.runningSince.Before(started) {
			continue
		}
		if !w.confirmedAt.Before(started) {
			w.runningSince, w.records = w.confirmedAt, 0
			if w.reportedUntil.Before(w.confirmedAt) {
				w.reportedUntil = w.confirmedAt
			}
			restarted++
			continue
		}
		p.windows.delete(w.uuid)
		dropped++
	}
	if dropped+restarted == 0 {
		return false
	}
	p.stats.windowsClosed.Add(int64(dropped))
	log.Printf("window ALERT=runtime_restarted ukpd_started_at=%s dropped=%d restarted=%d open_windows=%d "+
		"(guests died with an older ukpd; dropped ones bill again from their next running event)",
		started.Format(time.RFC3339), dropped, restarted, p.windows.len())
	return true
}

// emitWindow accounts a windowed usage record covering [w.reportedUntil, end]
// and advances the watermark. The record waits in p.pending until
// persistLocked appends it. Caller holds the windows lock.
func (p *processor) emitWindow(w *window, end time.Time, cause string) {
	if end.Before(w.reportedUntil) {
		// The watermark is already past this event's time: a wall-clock
		// flush billed a span that event time says had not happened yet —
		// i.e. already over-billed, and the true close is about to be
		// clamped to nothing. Loud, because it is a money bug.
		log.Printf("window ALERT=overbilled uuid=%s cause=%s overbilled_s=%.1f event_end=%s watermark=%s",
			w.uuid, cause, w.reportedUntil.Sub(end).Seconds(), end.Format(time.RFC3339), w.reportedUntil.Format(time.RFC3339))
		p.stats.overbilled.Add(1)
		end = w.reportedUntil
	}
	if end.Equal(w.reportedUntil) {
		p.debugf("window skip reason=zero_duration uuid=%s cause=%s at=%s", w.uuid, cause, end.Format(time.RFC3339))
		return
	}
	rec := p.recordFor(w, end)
	p.pending = append(p.pending, pendingRecord{Record: rec, Cause: cause})
	w.reportedUntil = end
	w.records++
}

// persistLocked saves the checkpoint and then appends the pending records.
// The checkpoint goes first. If the process dies between the two steps, the
// next run appends the same records again, and the writer skips those
// already in the file. Appending first would instead let a restart bill the
// same span again under a different id. When the checkpoint cannot
// be saved, the records wait in memory and are retried with the next commit
// or flush; a restart in the meantime recomputes them from the last saved
// checkpoint, so nothing is lost or billed twice. Caller holds the windows
// lock.
func (p *processor) persistLocked() {
	if !p.saveLocked() {
		return
	}
	if len(p.pending) == 0 {
		return
	}
	recs := make([]record, len(p.pending))
	for i, pr := range p.pending {
		recs[i] = pr.Record
	}
	if err := p.out.append(recs...); err != nil {
		// Kept in p.pending and in the checkpoint, so the next commit or
		// flush retries them; the writer skips any that did get written.
		p.stats.writeErrors.Add(1)
		log.Printf("record write_error records=%d err=%v (retried with the next commit or flush)", len(recs), err)
		if len(p.pending) >= pendingAlertThreshold {
			log.Printf("record ALERT=pending_backlog pending=%d (the output has not been writable for a while; the checkpoint grows with it)", len(p.pending))
		}
		return
	}
	for _, pr := range p.pending {
		rec := pr.Record
		p.stats.recordsWritten.Add(1)
		// The emitted record is the billing artifact, so log it in full:
		// this is the line to compare against what Vector shipped.
		log.Printf("record written cause=%s id=%s uuid=%s project=%s instance=%s vcpu_milli=%d memory_bytes=%d start=%s end=%s duration_s=%.1f",
			pr.Cause, rec.ID, rec.UUID, rec.Project, rec.Instance, rec.VcpuMilli, rec.MemoryBytes, rec.Start, rec.End, rec.DurationS)
	}
	p.pending = nil
	// If this save fails, the checkpoint on disk still lists the records
	// just written, and the writer skips them when a restart retries them.
	// That works only while they are still at the end of the current file,
	// so the file is not rotated until a save succeeds.
	if p.saveLocked() {
		p.out.rotateIfNeeded()
	}
}

// saveLocked writes the checkpoint, reporting whether it succeeded or there
// is no store. Caller holds the windows lock.
func (p *processor) saveLocked() bool {
	if p.store == nil {
		return true
	}
	if err := p.store.save(p.snapshotLocked()); err != nil {
		p.stats.checkpointErrors.Add(1)
		log.Printf("checkpoint ALERT=save_error path=%s pending=%d err=%v (records are held back until a save succeeds)",
			p.store.path, len(p.pending), err)
		return false
	}
	return true
}

// snapshotLocked captures the state the checkpoint stores. Caller holds the
// windows lock.
func (p *processor) snapshotLocked() checkpoint {
	cp := checkpoint{Events: p.pos, Pending: p.pending}
	for _, w := range p.windows.all() {
		sw := savedWindow{UUID: w.uuid, RunningSince: w.runningSince, ReportedUntil: w.reportedUntil, ConfirmedAt: w.confirmedAt}
		if w.resolved != nil {
			sw.Attribution = &savedInfo{
				Project:     w.resolved.project,
				Instance:    w.resolved.instance,
				VcpuMilli:   w.resolved.vcpuMilli,
				MemoryBytes: w.resolved.memoryBytes,
			}
		}
		cp.Windows = append(cp.Windows, sw)
	}
	sort.Slice(cp.Windows, func(i, j int) bool { return cp.Windows[i].UUID < cp.Windows[j].UUID })
	return cp
}

// restore loads the state of a checkpoint that resume has vetted, then
// appends any records the previous run accounted for but may not have
// written.
func (p *processor) restore(cp checkpoint) {
	p.windows.Lock()
	defer p.windows.Unlock()
	for _, sw := range cp.Windows {
		w := &window{uuid: sw.UUID, runningSince: sw.RunningSince, reportedUntil: sw.ReportedUntil, confirmedAt: sw.ConfirmedAt}
		if w.confirmedAt.IsZero() {
			w.confirmedAt = w.runningSince
		}
		if a := sw.Attribution; a != nil {
			w.resolved = &info{project: a.Project, instance: a.Instance, vcpuMilli: a.VcpuMilli, memoryBytes: a.MemoryBytes}
		}
		p.windows.put(w)
	}
	p.pos = cp.Events
	p.pending = append([]pendingRecord(nil), cp.Pending...)
	log.Printf("checkpoint restored windows=%d pending=%d offset=%d", len(cp.Windows), len(cp.Pending), cp.Events.Offset)
	if len(p.pending) > 0 {
		p.persistLocked()
	}
}

// resolveWindow attempts to resolve a window's attribution once, caching the
// result on w.resolved. Called both when a window opens — while the VM is
// guaranteed to be running — and again lazily from recordFor as a
// fallback/retry for anything still unresolved (e.g. the pod watch hadn't
// synced yet when the window opened).
//
// Resolving only at close/flush time (the original design) loses a real
// race: a short-lived instance can fully stop before this ever gets a
// chance to look it up. Resolving at open time wins that race.
func (p *processor) resolveWindow(w *window) {
	if w.resolved != nil {
		return
	}
	rec, reason := p.resolve.resolve(w.uuid)
	if rec != nil {
		w.resolved = rec
		log.Printf("resolve ok uuid=%s %s", w.uuid, rec)
		return
	}
	if reason != w.lastResolveLog {
		// Attribution retries every flush; log each distinct reason once
		// per window so a persistent failure does not repeat indefinitely.
		p.stats.unresolved.Add(1)
		log.Printf("resolve failed uuid=%s reason=%s (record emitted with project=\"-\")", w.uuid, reason)
		w.lastResolveLog = reason
	}
}

// recordFor resolves the instance's identity/resources and builds the record.
func (p *processor) recordFor(w *window, end time.Time) record {
	p.resolveWindow(w)
	rec := w.resolved
	start := w.reportedUntil
	dur := end.Sub(start).Seconds()
	if dur < 0 {
		dur = 0
	}
	out := record{
		ID:        windowID(w.uuid, start, end),
		Project:   "-",
		Instance:  "-",
		UUID:      w.uuid,
		Start:     start.UTC().Format(time.RFC3339),
		End:       end.UTC().Format(time.RFC3339),
		DurationS: dur,
	}
	if rec != nil {
		// An empty project (namespace unresolved or genuinely unlabeled)
		// stays "-" rather than becoming an empty string in the record.
		if rec.project != "" {
			out.Project = rec.project
		}
		out.Instance = rec.instance
		out.VcpuMilli = rec.vcpuMilli
		out.MemoryBytes = rec.memoryBytes
	}
	return out
}
