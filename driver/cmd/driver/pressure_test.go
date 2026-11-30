package main

import (
	"bytes"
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
	writeTestFile(t, filepath.Join(cgroups, "nan.slice/memory.pressure"), "some avg10=NaN avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")
	copyRecorded(t, "cgroup-memory/orca-memory.current.txt", filepath.Join(cgroups, "a/b/c/d/e/f/g/h/memory.current"))
	copyRecorded(t, "cgroup-memory/orca-memory.current.txt", filepath.Join(cgroups, "events.slice/memory.current"))
	writeTestFile(t, filepath.Join(cgroups, "events.slice/memory.events"), "low 0\n")
	copyRecorded(t, "cgroup-memory/orca-memory.current.txt", filepath.Join(cgroups, "psi.slice/memory.current"))
	writeTestFile(t, filepath.Join(cgroups, "psi.slice/memory.pressure"), "some avg10=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	dir := filepath.Join(state, "pressure")
	old := filepath.Join(dir, now.AddDate(0, 0, -9).Format(time.DateOnly)+".jsonl")
	recent := filepath.Join(dir, now.AddDate(0, 0, -7).Format(time.DateOnly)+".jsonl")
	other := filepath.Join(dir, "notes.txt")
	for _, path := range []string{old, recent, other} {
		writeTestFile(t, path, "{}\n")
	}

	if err := pressureSample(root, state, now); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "2026-11-30.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatalf("want exactly one newline-terminated line, got %q", raw)
	}
	var line struct {
		Time    string           `json:"time"`
		Host    map[string]any   `json:"host"`
		Cgroups []map[string]any `json:"cgroups"`
	}
	if err := json.Unmarshal(bytes.TrimSuffix(raw, []byte("\n")), &line); err != nil {
		t.Fatalf("line is not JSON: %v %s", err, raw)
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
	if _, err := parsePSI("some avg10=1.00 avg60=1.00\n", hostPSIFields, true); err == nil {
		t.Fatal("parsePSI accepted io/memory PSI without a full line")
	}
	if _, err := parsePSI("some avg10=1.00\n", hostPSIFields, false); err == nil {
		t.Fatal("parsePSI accepted a some line without avg60")
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("9-day-old file kept: %v", err)
	}
	for _, path := range []string{recent, other} {
		if got, err := os.ReadFile(path); err != nil || string(got) != "{}\n" {
			t.Fatalf("%s changed: %q %v", path, got, err)
		}
	}

	t.Run("append failure still prunes", func(t *testing.T) {
		root := t.TempDir()
		state := t.TempDir()
		dir := filepath.Join(state, "pressure")
		old := filepath.Join(dir, now.AddDate(0, 0, -9).Format(time.DateOnly)+".jsonl")
		writeTestFile(t, old, "{}\n")
		if err := os.MkdirAll(filepath.Join(dir, "2026-11-30.jsonl"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := pressureSample(root, state, now); err == nil {
			t.Fatal("pressureSample returned nil when the day file cannot be opened")
		}
		if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("9-day-old file kept after append failure: %v", err)
		}
	})

	t.Run("pool keeps only collected PSI fields", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "memory.current"), "2147483648\n")
		writeTestFile(t, filepath.Join(dir, "memory.pressure"), "some avg10=1.00 avg60=2.00 avg300=0.00 total=0\nfull avg10=3.00 total=0\n")
		writeTestFile(t, filepath.Join(dir, "io.pressure"), "some avg10=0.10 avg60=0.20 avg300=0.00 total=0\nfull avg10=0.10 total=0\n")
		pool, ok := readCgroupPool(dir)
		if !ok {
			t.Fatal("readCgroupPool skipped a cgroup whose collected PSI fields are all present")
		}
		for file, want := range map[string]string{
			"memory.pressure": `{"full":{"avg10":3},"some":{"avg10":1,"avg60":2}}`,
			"io.pressure":     `{"some":{"avg10":0.1,"avg60":0.2}}`,
		} {
			if got, _ := json.Marshal(pool[file]); string(got) != want {
				t.Fatalf("%s: got %s, want %s", file, got, want)
			}
		}
	})
}
