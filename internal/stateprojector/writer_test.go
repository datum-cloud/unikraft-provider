package stateprojector

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRotateIfNeeded(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "vm-state.usage")
	w := newOutputWriter(out, 10, 0, &stats{})

	if err := os.WriteFile(out, []byte("0123456789extra"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.rotateIfNeeded()

	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be renamed away, stat err = %v", out, err)
	}
	matches, err := filepath.Glob(out + ".*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected exactly one rotated file, got %v", matches)
	}
	got, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "0123456789extra" {
		t.Errorf("rotated file content = %q, want original content preserved", got)
	}
	if w.stats.rotations.Load() != 1 {
		t.Errorf("rotations counter = %d, want 1", w.stats.rotations.Load())
	}

	// Below threshold: no rotation.
	if err := os.WriteFile(out, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.rotateIfNeeded()
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("small file should not have been rotated away: %v", err)
	}

	// rotateSizeBytes <= 0 disables rotation entirely.
	w2 := newOutputWriter(out, 0, 0, &stats{})
	if err := os.WriteFile(out, make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	w2.rotateIfNeeded()
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("rotateSizeBytes=0 must disable rotation: %v", err)
	}
}

func TestCleanupOldRotations(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "vm-state.usage")
	w := newOutputWriter(out, 0, time.Hour, &stats{})

	old := fmt.Sprintf("%s.%d", out, time.Now().Add(-2*time.Hour).Unix())
	recent := fmt.Sprintf("%s.%d", out, time.Now().Add(-10*time.Minute).Unix())
	notOurs := out + ".garbage"
	for _, f := range []string{old, recent, notOurs} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	w.cleanupOldRotations()

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("expected old rotated file to be deleted, stat err = %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Errorf("recent rotated file should survive: %v", err)
	}
	if _, err := os.Stat(notOurs); err != nil {
		t.Errorf("non-numeric-suffixed file must not be touched: %v", err)
	}
	if w.stats.rotationDeletes.Load() != 1 {
		t.Errorf("rotationDeletes counter = %d, want 1", w.stats.rotationDeletes.Load())
	}

	// rotateMaxAge <= 0 disables the backstop entirely.
	w2 := newOutputWriter(out, 0, 0, &stats{})
	veryOld := fmt.Sprintf("%s.%d", out, time.Now().Add(-1000*time.Hour).Unix())
	if err := os.WriteFile(veryOld, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	w2.cleanupOldRotations()
	if _, err := os.Stat(veryOld); err != nil {
		t.Errorf("rotateMaxAge=0 must disable the backstop: %v", err)
	}
}

// However much is written, only the newest rotated files are kept, so the space
// used does not grow with traffic.
func TestRotationKeepsAtMostMaxFiles(t *testing.T) {
	out := filepath.Join(t.TempDir(), "vm-state.usage")
	w := newOutputWriter(out, 1, 48*time.Hour, &stats{})
	w.rotateMaxFiles = 1

	now := time.Now()
	older := fmt.Sprintf("%s.%d", out, now.Add(-3*time.Hour).Unix())
	newer := fmt.Sprintf("%s.%d", out, now.Add(-time.Hour).Unix())
	notOurs := out + ".garbage"
	for _, f := range []string{older, newer, notOurs, out} {
		if err := os.WriteFile(f, []byte("xx"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reader, err := os.Open(newer)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()

	w.rotateIfNeeded()

	left, err := filepath.Glob(out + ".*")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("files left = %v, want the newest rotation and the file that is not ours", left)
	}
	for _, f := range []string{older, newer} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s should be deleted, stat err = %v", f, err)
		}
	}
	if _, err := os.Stat(notOurs); err != nil {
		t.Errorf("non-numeric-suffixed file must not be touched: %v", err)
	}
	if got := w.stats.rotationDeletes.Load(); got != 2 {
		t.Errorf("rotationDeletes counter = %d, want 2", got)
	}
	if b, err := io.ReadAll(reader); err != nil || string(b) != "xx" {
		t.Errorf("a reader with the deleted file open read %q, err %v", b, err)
	}
}

// With no age limit, the count still applies.
func TestRotationMaxFilesWithoutMaxAge(t *testing.T) {
	out := filepath.Join(t.TempDir(), "vm-state.usage")
	w := newOutputWriter(out, 0, 0, &stats{})
	w.rotateMaxFiles = 1
	older := fmt.Sprintf("%s.%d", out, 1000)
	newer := fmt.Sprintf("%s.%d", out, 2000)
	for _, f := range []string{older, newer} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w.cleanupOldRotations()
	if _, err := os.Stat(older); !os.IsNotExist(err) {
		t.Errorf("the older rotation should be deleted, stat err = %v", err)
	}
	if _, err := os.Stat(newer); err != nil {
		t.Errorf("the newest rotation should survive: %v", err)
	}
}

// A batch appended again, after a restart or a retried write, adds only the
// records the file does not already end with.
func TestAppendSkipsRecordsAlreadyWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vm-state.usage")
	w := newOutputWriter(path, 0, 0, &stats{})
	a := record{ID: "a", UUID: "u", DurationS: 1}
	b := record{ID: "b", UUID: "u", DurationS: 2}
	if err := w.append(a); err != nil {
		t.Fatal(err)
	}
	if err := w.append(a, b); err != nil {
		t.Fatal(err)
	}
	recs := readRecords(t, path)
	if len(recs) != 2 || recs[0].ID != "a" || recs[1].ID != "b" {
		t.Fatalf("records = %+v, want a then b once each", recs)
	}
}

// A write cut short leaves a partial last line. The next append starts on a
// new line, so the partial line cannot swallow its first record.
func TestAppendAfterCutLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vm-state.usage")
	if err := os.WriteFile(path, []byte(`{"id":"a","uuid":"u"}`+"\n"+`{"id":"b","uu`), 0o644); err != nil {
		t.Fatal(err)
	}
	w := newOutputWriter(path, 0, 0, &stats{})
	if err := w.append(record{ID: "b", UUID: "u"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != 3 || lines[2] != `{"id":"b","project":"","instance":"","uuid":"u","vcpu_milli":0,"memory_bytes":0,"start":"","end":"","duration_s":0}` {
		t.Fatalf("file after append = %q", b)
	}
}
