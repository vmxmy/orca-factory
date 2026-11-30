package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	write(filepath.Join(root, "proc/pressure/memory"), recorded("proc-pressure-memory.txt"))
	write(filepath.Join(root, "proc/pressure/io"), recorded("proc-pressure-io.txt"))
	cgroups := filepath.Join(root, "sys/fs/cgroup")
	big := filepath.Join(cgroups, "user.slice/orca.slice")
	write(filepath.Join(big, "memory.current"), []byte("2147483648\n"))
	write(filepath.Join(big, "memory.max"), recorded("cgroup-memory/orca-memory.max.txt"))
	write(filepath.Join(big, "memory.pressure"), recorded("cgroup-memory/orca-memory.pressure.txt"))
	write(filepath.Join(big, "memory.events"), recorded("cgroup-memory/orca-memory.events.txt"))
	write(filepath.Join(big, "io.pressure"), recorded("cgroup-memory/orca-io.pressure.txt"))
	write(filepath.Join(cgroups, "small.slice/memory.current"), []byte("104857600\n"))
	write(filepath.Join(cgroups, "a/b/c/d/e/f/g/h/memory.current"), []byte("2147483648\n"))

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
	if len(line.Cgroups) != 1 || line.Cgroups[0]["path"] != "/user.slice/orca.slice" {
		t.Fatalf("cgroups: %v", line.Cgroups)
	}
	pool := line.Cgroups[0]
	if pool["memory.current"] != float64(2<<30) || pool["memory.max"] != float64(38654705664) {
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
