package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPressureSampleRecordsPools(t *testing.T) {
	root := t.TempDir()
	state := t.TempDir()
	recorded := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join("../../testdata/recorded", name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	write := func(path string, data []byte) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "proc/meminfo"), recorded("proc-meminfo.txt"))
	write(filepath.Join(root, "proc/pressure/cpu"), recorded("proc-pressure-io.txt"))
	write(filepath.Join(root, "proc/pressure/memory"), recorded("proc-pressure-memory.txt"))
	write(filepath.Join(root, "proc/pressure/io"), recorded("proc-pressure-io.txt"))
	cgroups := filepath.Join(root, "sys/fs/cgroup")
	big := filepath.Join(cgroups, "user.slice/orca.slice")
	write(filepath.Join(big, "memory.current"), recorded("cgroup-memory/orca-memory.current.txt"))
	write(filepath.Join(big, "memory.max"), recorded("cgroup-memory/orca-memory.max.txt"))
	write(filepath.Join(big, "memory.swap.current"), recorded("cgroup-memory/workloads-memory.current.txt"))
	write(filepath.Join(big, "memory.pressure"), recorded("cgroup-memory/orca-memory.pressure.txt"))
	write(filepath.Join(big, "memory.events"), recorded("cgroup-memory/orca-memory.events.txt"))
	write(filepath.Join(big, "io.pressure"), recorded("cgroup-memory/orca-io.pressure.txt"))
	write(filepath.Join(cgroups, "small.slice/memory.current"), []byte("104857600\n"))
	write(filepath.Join(cgroups, "nan.slice/memory.current"), recorded("cgroup-memory/orca-memory.current.txt"))
	write(filepath.Join(cgroups, "nan.slice/memory.pressure"), []byte("some avg10=NaN avg60=0.00 avg300=0.00 total=0\n"))
	write(filepath.Join(cgroups, "a/b/c/d/e/f/g/h/memory.current"), recorded("cgroup-memory/orca-memory.current.txt"))

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	dir := filepath.Join(state, "pressure")
	old := filepath.Join(dir, now.AddDate(0, 0, -9).Format("2006-01-02")+".jsonl")
	recent := filepath.Join(dir, now.AddDate(0, 0, -7).Format("2006-01-02")+".jsonl")
	other := filepath.Join(dir, "notes.txt")
	for _, path := range []string{old, recent, other} {
		write(path, []byte("{}\n"))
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
	if line.Host["MemAvailable"] != float64(33843404*1024) || line.Host["SwapFree"] != float64(616556*1024) {
		t.Fatalf("host memory: %v", line.Host)
	}
	cpu, _ := line.Host["cpu"].(map[string]any)
	if cpuSome, _ := cpu["some"].(map[string]any); cpuSome["avg60"] != 1.14 {
		t.Fatalf("host cpu: %v", line.Host)
	}
	if len(line.Cgroups) != 1 || line.Cgroups[0]["path"] != "/user.slice/orca.slice" {
		t.Fatalf("cgroups: %v", line.Cgroups)
	}
	pool := line.Cgroups[0]
	if pool["memory.current"] != float64(10319032320) || pool["memory.max"] != float64(38654705664) || pool["memory.swap.current"] != float64(8672956416) {
		t.Fatalf("pool memory: %v", pool)
	}
	events, ok := pool["memory.events"].(map[string]any)
	if !ok || events["max"] != float64(0) || events["oom_kill"] != float64(0) {
		t.Fatalf("memory.events: %v", pool["memory.events"])
	}
	io, ok := pool["io.pressure"].(map[string]any)
	if !ok || io["some"].(map[string]any)["avg60"] != 0.25 || io["full"] != nil {
		t.Fatalf("io.pressure: %v", pool["io.pressure"])
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("9-day-old file kept: %v", err)
	}
	for _, path := range []string{recent, other} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s removed: %v", path, err)
		}
	}
}

func TestPressureSampleExpiredWritesNothing(t *testing.T) {
	state := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	if err := pressureSample(ctx, t.TempDir(), state, now); err == nil {
		t.Fatal("expired sample returned nil")
	}
	if _, err := os.Stat(filepath.Join(state, "pressure", "2026-11-30.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired sample wrote the day file: %v", err)
	}
}

func TestPressureSampleRefusesSymlinkedDir(t *testing.T) {
	state := t.TempDir()
	target := t.TempDir()
	old := filepath.Join(target, "2026-11-01.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
