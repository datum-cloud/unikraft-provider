// This file appends usage records to the output JSONL file and owns its
// size-based rotation and age-based rotated-file cleanup.

package stateprojector

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// record is one windowed billing record written to the output JSONL stream.
type record struct {
	ID          string  `json:"id"`
	Project     string  `json:"project"`
	Instance    string  `json:"instance"`
	UUID        string  `json:"uuid"`
	VcpuMilli   int64   `json:"vcpu_milli"`
	MemoryBytes int64   `json:"memory_bytes"`
	Start       string  `json:"start"`
	End         string  `json:"end"`
	DurationS   float64 `json:"duration_s"`
}

// windowID is a deterministic id for a (uuid, start, end) window, for
// downstream dedup on replay.
func windowID(uuid string, start, end time.Time) string {
	sum := md5.Sum(fmt.Appendf(nil, "%s|%s|%s", uuid, start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:])
}

// outputWriter appends records to a JSONL file and owns its rotation.
type outputWriter struct {
	path            string
	rotateSizeBytes int64
	rotateMaxAge    time.Duration
	// rotateMaxFiles caps how many rotated files are kept, whatever their
	// age. 0 keeps them all until rotateMaxAge.
	rotateMaxFiles int
	stats          *stats
}

func newOutputWriter(path string, rotateSizeBytes int64, rotateMaxAge time.Duration, stats *stats) *outputWriter {
	return &outputWriter{path: path, rotateSizeBytes: rotateSizeBytes, rotateMaxAge: rotateMaxAge, stats: stats}
}

// append writes recs as one JSON line each, in a single write. A record
// whose id is already among the last lines of the file is skipped, so a
// batch retried after a failed or cut-short write, or appended again after a
// restart, adds only what is missing. Only this projector appends, and it
// rotates the file only once the checkpoint no longer lists anything it
// wrote, so an earlier attempt is always at the end of the current file. If that attempt was cut short
// mid-line, a newline goes first, so the cut line cannot swallow the next
// record.
func (w *outputWriter) append(recs ...record) error {
	f, err := os.OpenFile(w.path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	tail, err := readTail(f, 64*1024+int64(len(recs))*1024)
	if err != nil {
		return err
	}
	seen := recordIDs(tail)

	var buf []byte
	for _, rec := range recs {
		if seen[rec.ID] {
			log.Printf("record skip reason=already_written id=%s uuid=%s", rec.ID, rec.UUID)
			continue
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		buf = append(append(buf, b...), '\n')
	}
	if len(buf) == 0 {
		return nil
	}
	if len(tail) > 0 && tail[len(tail)-1] != '\n' {
		buf = append([]byte{'\n'}, buf...)
	}
	if _, err := f.Write(buf); err != nil {
		return err
	}
	return f.Sync()
}

// readTail returns up to the last max bytes of f.
func readTail(f *os.File, max int64) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	n := min(fi.Size(), max)
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, fi.Size()-n); err != nil && err != io.EOF {
		return nil, err
	}
	return buf, nil
}

// recordIDs returns the ids of the complete records in tail. The first line
// may be cut by where the tail starts; it does not parse and is ignored.
func recordIDs(tail []byte) map[string]bool {
	ids := make(map[string]bool)
	for line := range bytes.SplitSeq(tail, []byte{'\n'}) {
		var r struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(line, &r) == nil && r.ID != "" {
			ids[r.ID] = true
		}
	}
	return ids
}

// rotateIfNeeded renames the output file once it reaches rotateSizeBytes, so
// a reader with the file already open keeps growing under its original name
// while a rotated-away one stops changing and gets a final EOF. The next
// append recreates the path fresh (O_CREATE). Renaming — never truncating in
// place — is what makes this safe: a rename only changes a directory entry,
// so an existing open handle keeps reading the same underlying data to
// whatever became its final content.
func (w *outputWriter) rotateIfNeeded() {
	if w.rotateSizeBytes <= 0 {
		return
	}
	info, err := os.Stat(w.path)
	if err != nil {
		return // nothing to rotate yet
	}
	if info.Size() < w.rotateSizeBytes {
		return
	}
	rotated := fmt.Sprintf("%s.%d", w.path, time.Now().Unix())
	if err := os.Rename(w.path, rotated); err != nil {
		log.Printf("rotate error=%v path=%s size_bytes=%d", err, w.path, info.Size())
		return
	}
	w.stats.rotations.Add(1)
	log.Printf("rotate done from=%s to=%s size_bytes=%d threshold_bytes=%d", w.path, rotated, info.Size(), w.rotateSizeBytes)
	w.cleanupOldRotations()
}

// cleanupOldRotations deletes rotated files older than rotateMaxAge, and the
// oldest ones beyond rotateMaxFiles. The count is what bounds the space used:
// where the output is on a tmpfs, every file kept is charged to this
// container's memory, and age alone lets that grow with the node's traffic.
//
// The age limit is a disk-safety backstop, not the primary cleanup path. The
// correct owner of deletion is Vector, which alone knows a file was fully
// shipped downstream. Age is read from the rotation timestamp embedded in the
// filename by rotateIfNeeded, not the file's mtime (which rename does not
// update).
func (w *outputWriter) cleanupOldRotations() {
	if w.rotateMaxAge <= 0 && w.rotateMaxFiles <= 0 {
		return
	}
	matches, err := filepath.Glob(w.path + ".*")
	if err != nil {
		log.Printf("rotate cleanup_error err=%v", err)
		return
	}
	type rotation struct {
		path string
		ts   int64
	}
	var kept []rotation
	now := time.Now()
	for _, f := range matches {
		idx := strings.LastIndex(f, ".")
		if idx < 0 {
			continue
		}
		ts, err := strconv.ParseInt(f[idx+1:], 10, 64)
		if err != nil {
			// Not one of ours (or malformed) — skip rather than guess.
			continue
		}
		age := now.Sub(time.Unix(ts, 0))
		if w.rotateMaxAge <= 0 || age < w.rotateMaxAge {
			kept = append(kept, rotation{path: f, ts: ts})
			continue
		}
		if err := os.Remove(f); err != nil {
			log.Printf("rotate delete_error path=%s age=%s err=%v", f, age.Round(time.Second), err)
			continue
		}
		w.stats.rotationDeletes.Add(1)
		log.Printf("rotate deleted reason=age_backstop path=%s age=%s max_age=%s", f, age.Round(time.Second), w.rotateMaxAge)
	}
	if w.rotateMaxFiles <= 0 || len(kept) <= w.rotateMaxFiles {
		return
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].ts < kept[j].ts })
	for _, r := range kept[:len(kept)-w.rotateMaxFiles] {
		if err := os.Remove(r.path); err != nil {
			log.Printf("rotate delete_error path=%s err=%v", r.path, err)
			continue
		}
		w.stats.rotationDeletes.Add(1)
		log.Printf("rotate deleted reason=max_files path=%s max_files=%d", r.path, w.rotateMaxFiles)
	}
}
