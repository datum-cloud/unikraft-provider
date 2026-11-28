// This file keeps the processor's state on disk, so restarting this projector
// does not change what gets billed. The checkpoint holds every open window,
// how far into the events file that state reaches, and the records the
// processor has accounted for but may not have appended to the output yet.
// It is replaced atomically, and service.go holds a lock (lock.go) so only
// one projector on a node reads or writes it.

package stateprojector

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const checkpointVersion = 1

// position is how far into the events file the processor's state reaches,
// and which file that is (device and inode), so a restart can tell the file
// it stopped in from one that replaced it.
type position struct {
	Offset int64  `json:"offset"`
	Dev    uint64 `json:"dev,omitempty"`
	Ino    uint64 `json:"ino,omitempty"`
}

// positionIn returns offset within the file fi describes.
func positionIn(fi os.FileInfo, offset int64) position {
	pos := position{Offset: offset}
	if fi == nil {
		return pos
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		// Dev is uint64 on Linux and int32 on macOS, where the tests also run.
		pos.Dev, pos.Ino = uint64(st.Dev), st.Ino
	}
	return pos
}

// sameFile reports whether fi is the file p was taken in. A position with no
// recorded identity matches any file.
func (p position) sameFile(fi os.FileInfo) bool {
	if p.Ino == 0 {
		return true
	}
	other := positionIn(fi, 0)
	return other.Dev == p.Dev && other.Ino == p.Ino
}

// savedWindow is an open window as the checkpoint stores it. Attribution is
// kept with it because a restart replays the events backlog before the pod
// watch has synced, and a window that closes in that backlog could not be
// attributed otherwise.
type savedWindow struct {
	UUID          string     `json:"uuid"`
	RunningSince  time.Time  `json:"running_since"`
	ReportedUntil time.Time  `json:"reported_until"`
	Attribution   *savedInfo `json:"attribution,omitempty"`
}

type savedInfo struct {
	Project     string `json:"project"`
	Instance    string `json:"instance"`
	VcpuMilli   int64  `json:"vcpu_milli"`
	MemoryBytes int64  `json:"memory_bytes"`
}

// pendingRecord is a record whose span the window's watermark already
// covers, waiting to be appended to the output.
type pendingRecord struct {
	Record record `json:"record"`
	Cause  string `json:"cause"`
}

type checkpoint struct {
	Version int    `json:"version"`
	BootID  string `json:"boot_id,omitempty"`
	// SavedAt is when this checkpoint was written. A ukpd that started
	// after it has killed every guest the windows describe.
	SavedAt time.Time       `json:"saved_at"`
	Events  position        `json:"events"`
	Windows []savedWindow   `json:"windows"`
	Pending []pendingRecord `json:"pending,omitempty"`
}

// readBootID returns the kernel's id for the current boot, which containers
// share with the host. It is empty where the file does not exist, as on the
// macOS machines the tests also run on.
var readBootID = func() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// checkpointStore reads and writes the checkpoint next to the events file.
type checkpointStore struct {
	path string // <events-path>.checkpoint
	// legacyPath is the plain offset file earlier versions resumed from.
	// It is still written, so rolling back to such a version resumes where
	// this one stopped instead of replaying the whole events file.
	legacyPath string // <events-path>.offset
	bootID     string
}

func newCheckpointStore(eventsPath string) *checkpointStore {
	return &checkpointStore{
		path:       eventsPath + ".checkpoint",
		legacyPath: eventsPath + ".offset",
		bootID:     readBootID(),
	}
}

// load returns the stored checkpoint, and false when there is none.
func (s *checkpointStore) load() (checkpoint, bool, error) {
	var cp checkpoint
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return cp, false, nil
	}
	if err != nil {
		return cp, false, err
	}
	if err := json.Unmarshal(b, &cp); err != nil {
		return cp, false, fmt.Errorf("decode %s: %w", s.path, err)
	}
	if cp.Version != checkpointVersion {
		return cp, false, fmt.Errorf("%s: version %d, want %d", s.path, cp.Version, checkpointVersion)
	}
	return cp, true, nil
}

// legacyOffset returns the offset in the plain offset file, and false when
// there is none or it does not parse.
func (s *checkpointStore) legacyOffset() (int64, bool) {
	b, err := os.ReadFile(s.legacyPath)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// save replaces the checkpoint atomically: a crash leaves either the old one
// or the new one, never a mix.
func (s *checkpointStore) save(cp checkpoint) error {
	cp.Version = checkpointVersion
	cp.BootID = s.bootID
	cp.SavedAt = time.Now().UTC()
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path, b); err != nil {
		return err
	}
	// Written after the checkpoint, so it never runs ahead of it: resume
	// reads an offset file ahead of the checkpoint as a sign that an earlier
	// version ran in between. Only a rollback or that check reads it, so a
	// failure is not worth stopping for.
	_ = writeFileAtomic(s.legacyPath, []byte(strconv.FormatInt(cp.Events.Offset, 10)))
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	// A fixed temp name is safe because the lock allows one writer.
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	// Persist the rename itself.
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

// resumeEnv is what resume checks a checkpoint against.
type resumeEnv struct {
	bootID string
	// events is the events file as it is now; nil when it does not exist.
	events os.FileInfo
	// legacyOffset is the plain offset file's value, if hasLegacy.
	legacyOffset int64
	hasLegacy    bool
	// ukpdStartedAt is when ukpd on this node last started, if ukpdKnown.
	ukpdStartedAt time.Time
	ukpdKnown     bool
}

// resume decides how much of a stored checkpoint still holds. Pending
// records always hold: they describe usage that already happened. Open
// windows hold only when every guest they describe can still be running and
// every event that could have closed them is still ahead in the events file:
//
//   - ukpd has run without a restart since the checkpoint was saved, and the
//     node has not rebooted. Guests die with ukpd, and it may not write a
//     stop event for each of them.
//   - The events file is the one the checkpoint read, at least as long as it
//     was. When it is not, reading restarts at its start.
//   - No earlier version ran after the checkpoint. That version moves the
//     plain offset file past the checkpoint and bills the events in between
//     itself, so reading resumes at its offset instead.
//
// Keeping a window that fails a check could bill a stopped guest until its
// next event, so such windows are dropped and their instances are billed
// again from their next running event. The returned reason is empty when the
// windows hold.
func resume(cp checkpoint, env resumeEnv) (checkpoint, string) {
	var reasons []string
	if cp.BootID != "" && env.bootID != "" && cp.BootID != env.bootID {
		reasons = append(reasons, "node_rebooted")
	}
	switch {
	case !env.ukpdKnown:
		reasons = append(reasons, "runtime_unknown")
	case !env.ukpdStartedAt.Before(cp.SavedAt.Truncate(time.Second)):
		// The kubelet reports start times to the second, so a start in the
		// same second as the save counts as after it.
		reasons = append(reasons, "runtime_restarted")
	}
	switch {
	case env.events == nil:
		reasons = append(reasons, "events_file_missing")
		cp.Events = position{}
	case !cp.Events.sameFile(env.events):
		reasons = append(reasons, "events_file_replaced")
		cp.Events = position{}
	case env.events.Size() < cp.Events.Offset:
		reasons = append(reasons, "events_file_truncated")
		cp.Events = position{}
	case env.hasLegacy && env.legacyOffset > cp.Events.Offset:
		reasons = append(reasons, "checkpoint_stale")
		cp.Events.Offset = env.legacyOffset
	}
	if len(reasons) == 0 {
		return cp, ""
	}
	cp.Windows = nil
	return cp, strings.Join(reasons, ",")
}
