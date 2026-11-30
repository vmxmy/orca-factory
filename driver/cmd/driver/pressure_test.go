package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestPressureSampleRecordsPools(t *testing.T) {
	root := t.TempDir()
	state := t.TempDir()
	for file, sample := range map[string]string{
		"proc/meminfo":         "proc-meminfo.txt",
		"proc/pressure/cpu":    "proc-pressure-cpu.txt",
		"proc/pressure/memory": "proc-pressure-memory.txt",
		"proc/pressure/io":     "proc-pressure-io.txt",
	} {
		copyRecorded(t, sample, filepath.Join(root, file))
	}
	cgroups := filepath.Join(root, "sys/fs/cgroup")
	big := filepath.Join(cgroups, "user.slice/orca.slice")
	writeTestFile(t, filepath.Join(big, "memory.current"), "2147483648\n")
	for file, sample := range map[string]string{
		"memory.max":          "orca-memory.max.txt",
		"memory.swap.current": "orca-memory.swap.current.txt",
		"memory.pressure":     "orca-memory.pressure.txt",
		"memory.events":       "orca-memory.events.txt",
		"io.pressure":         "orca-io.pressure.txt",
	} {
		copyRecorded(t, "cgroup-memory/"+sample, filepath.Join(big, file))
	}
	writeTestFile(t, filepath.Join(cgroups, "small.slice/memory.current"), "104857600\n")
	copyRecorded(t, "cgroup-memory/orca-memory.current.txt", filepath.Join(cgroups, "nan.slice/memory.current"))
	writeTestFile(t, filepath.Join(cgroups, "nan.slice/memory.pressure"), "some avg10=NaN avg60=0.00 avg300=0.00 total=0\n")
	copyRecorded(t, "cgroup-memory/orca-memory.current.txt", filepath.Join(cgroups, "a/b/c/d/e/f/g/h/memory.current"))

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	dir := filepath.Join(state, "pressure")
	old := filepath.Join(dir, now.AddDate(0, 0, -9).Format(time.DateOnly)+".jsonl")
	recent := filepath.Join(dir, now.AddDate(0, 0, -7).Format(time.DateOnly)+".jsonl")
	other := filepath.Join(dir, "notes.txt")
	for _, path := range []string{old, recent, other} {
		writeTestFile(t, path, "{}\n")
	}

	if err := pressureSample(context.Background(), root, state, now); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "2026-11-30.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("want one line, got %q", raw)
	}
	var line struct {
		Time    string           `json:"time"`
		Host    map[string]any   `json:"host"`
		Cgroups []map[string]any `json:"cgroups"`
	}
	if err := json.Unmarshal(lines[0], &line); err != nil {
		t.Fatalf("line is not JSON: %v %s", err, lines[0])
	}
	if _, err := time.Parse(time.RFC3339, line.Time); err != nil {
		t.Fatalf("time: %v", err)
	}
	if line.Host["MemAvailable"] != float64(33843404*1024) || line.Host["SwapFree"] != float64(616556*1024) || line.Host["error"] != nil {
		t.Fatalf("host memory: %v", line.Host)
	}
	for kind, want := range map[string]string{
		"cpu":    `{"full":{"avg10":0,"avg60":0},"some":{"avg10":0.62,"avg60":1.18}}`,
		"io":     `{"full":{"avg10":0.44,"avg60":1.02},"some":{"avg10":0.47,"avg60":1.14}}`,
		"memory": `{"full":{"avg10":0,"avg60":0},"some":{"avg10":0,"avg60":0}}`,
	} {
		if got, _ := json.Marshal(line.Host[kind]); string(got) != want {
			t.Fatalf("host %s: got %s, want %s", kind, got, want)
		}
	}
	if len(line.Cgroups) != 1 {
		t.Fatalf("cgroups: %v", line.Cgroups)
	}
	pool, _ := json.Marshal(line.Cgroups[0])
	wantPool := `{"io.pressure":{"some":{"avg10":0.3,"avg60":0.25}},"memory.current":2147483648,` +
		`"memory.events":{"high":0,"max":0,"oom":0,"oom_kill":0},"memory.max":38654705664,` +
		`"memory.pressure":{"full":{"avg10":0},"some":{"avg10":0,"avg60":0}},"memory.swap.current":152408064,"path":"/user.slice/orca.slice"}`
	if string(pool) != wantPool {
		t.Fatalf("pool:\ngot  %s\nwant %s", pool, wantPool)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("9-day-old file kept: %v", err)
	}
	for _, path := range []string{recent, other} {
		if got, err := os.ReadFile(path); err != nil || string(got) != "{}\n" {
			t.Fatalf("%s changed: %q %v", path, got, err)
		}
	}
}

func TestPressureSampleCutsTodaysTornTail(t *testing.T) {
	state := t.TempDir()
	today := filepath.Join(state, "pressure", "2026-11-30.jsonl")
	earlier := filepath.Join(state, "pressure", "2026-11-29.jsonl")
	writeTestFile(t, today, "{\"n\":1}\n{\"n\":")
	writeTestFile(t, earlier, "{\"n\":2}\n{\"n\":3")
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	if err := pressureSample(context.Background(), t.TempDir(), state, now); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(today)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != 2 || string(lines[0]) != `{"n":1}` || !json.Valid(lines[1]) {
		t.Fatalf("today: %q", raw)
	}
	if got, err := os.ReadFile(earlier); err != nil || string(got) != "{\"n\":2}\n{\"n\":3" {
		t.Fatalf("earlier day changed: %q %v", got, err)
	}
}

func TestPressureSampleExpiredWritesNothing(t *testing.T) {
	state := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	if err := pressureSample(ctx, t.TempDir(), state, now); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want canceled", err)
	}
	if _, err := os.Stat(filepath.Join(state, "pressure", "2026-11-30.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("day file created after expiry: %v", err)
	}
}

func TestPressureDeadlineWhileDayFileLocked(t *testing.T) {
	state := t.TempDir()
	day := filepath.Join(state, "pressure", "2026-11-30.jsonl")
	writeTestFile(t, day, "{}\n")
	held, err := os.Open(day)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := held.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	sampled := make(chan error, 1)
	go func() { sampled <- pressureSample(ctx, t.TempDir(), state, now) }()
	select {
	case err := <-sampled:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("sample: got %v, want deadline exceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("pressureSample waited on the locked day file past its deadline")
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(day); err != nil || string(got) != "{}\n" {
		t.Fatalf("day file after the deadline: %q %v", got, err)
	}
}

func TestPressureSampleRefusesSymlinkedDir(t *testing.T) {
	state := t.TempDir()
	target := t.TempDir()
	old := filepath.Join(target, "2026-11-01.jsonl")
	writeTestFile(t, old, "{}\n")
	if err := os.Symlink(target, filepath.Join(state, "pressure")); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	if err := pressureSample(context.Background(), t.TempDir(), state, now); err == nil {
		t.Fatal("symlinked pressure dir accepted")
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("file in symlink target removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "2026-11-30.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("day file written into symlink target: %v", err)
	}
}

func TestPressurePruneStaysInOpenedDir(t *testing.T) {
	state := t.TempDir()
	dir, err := openPressureDir(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dir.Close(); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(state, "pressure")
	writeTestFile(t, filepath.Join(path, "2026-11-01.jsonl"), "{}\n")
	moved := filepath.Join(state, "moved")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	writeTestFile(t, filepath.Join(target, "2026-11-01.jsonl"), "{}\n")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := prunePressure(context.Background(), dir, time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "2026-11-01.jsonl")); err != nil {
		t.Fatalf("file in symlink target removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(moved, "2026-11-01.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opened directory not pruned: %v", err)
	}
}
