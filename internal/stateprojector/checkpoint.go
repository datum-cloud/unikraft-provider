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
	Version int             `json:"version"`
	BootID  string          `json:"boot_id,omitempty"`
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

// legacyOffset returns the offset an earlier version saved, or 0.
func (s *checkpointStore) legacyOffset() int64 {
	b, err := os.ReadFile(s.legacyPath)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// save replaces the checkpoint atomically: a crash leaves either the old one
// or the new one, never a mix.
func (s *checkpointStore) save(cp checkpoint) error {
	cp.Version = checkpointVersion
	cp.BootID = s.bootID
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path, b); err != nil {
		return err
	}
	// Best effort: only a rollback reads it.
	_ = os.WriteFile(s.legacyPath, []byte(strconv.FormatInt(cp.Events.Offset, 10)), 0o644)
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

// resume decides how much of a stored checkpoint still holds, given the
// current boot id and the events file as it is now (nil when it does not
// exist). Pending records always hold: they describe usage that already
// happened. Open windows hold only when the node has not rebooted and the
// events file is the one the checkpoint read, at least as long as it was.
// Otherwise events that would have closed a window may be gone, and keeping
// that window open would bill a stopped instance, so the windows are dropped
// and their instances bill again from their next running event. When the
// file is not the one the checkpoint read, reading restarts at its start.
// The returned reason is empty when the windows hold.
func resume(cp checkpoint, bootID string, events os.FileInfo) (checkpoint, string) {
	var reasons []string
	if cp.BootID != "" && bootID != "" && cp.BootID != bootID {
		reasons = append(reasons, "node_rebooted")
	}
	switch {
	case events == nil:
		reasons = append(reasons, "events_file_missing")
		cp.Events = position{}
	case !cp.Events.sameFile(events):
		reasons = append(reasons, "events_file_replaced")
		cp.Events = position{}
	case events.Size() < cp.Events.Offset:
		reasons = append(reasons, "events_file_truncated")
		cp.Events = position{}
	}
	if len(reasons) == 0 {
		return cp, ""
	}
	cp.Windows = nil
	return cp, strings.Join(reasons, ",")
}
