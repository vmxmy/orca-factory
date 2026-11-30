package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	pressureMinCgroupBytes = 256 << 20
	pressureMaxDepth       = 7
	pressureKeepDays       = 8
)

var (
	hostPSIFields         = map[string][]string{"some": {"avg10", "avg60"}, "full": {"avg10", "avg60"}}
	cgroupMemoryPSIFields = map[string][]string{"some": {"avg10", "avg60"}, "full": {"avg10"}}
	cgroupIOPSIFields     = map[string][]string{"some": {"avg10", "avg60"}}
)

func init() { Register("pressure", pressure) }

// pressure appends one sample per run. It has no deadline of its own: the
// systemd unit's TimeoutStartSec bounds the run.
func pressure(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: orca-factory-driver pressure")
		return 2
	}
	state := logStateRoot()
	if state == "" {
		fmt.Fprintln(os.Stderr, "cannot resolve state root")
		return 1
	}
	if err := pressureSample("", state, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "pressure:", err)
		return 1
	}
	return 0
}

// pressureSample reads host and cgroup files under root ("" in production),
// appends the line to <state>/pressure/<date>.jsonl with a single write and
// removes day files older than pressureKeepDays.
func pressureSample(root, state string, now time.Time) error {
	line, err := json.Marshal(map[string]any{
		"time":    now.Format(time.RFC3339),
		"host":    pressureHost(root),
		"cgroups": pressureCgroups(root + "/sys/fs/cgroup"),
	})
	if err != nil {
		return err
	}
	dir := filepath.Join(state, "pressure")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, appendErr := os.OpenFile(filepath.Join(dir, now.Format(time.DateOnly)+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if appendErr == nil {
		_, writeErr := file.Write(append(line, '\n'))
		appendErr = errors.Join(writeErr, file.Close())
	}
	return errors.Join(appendErr, prunePressure(dir, now))
}

func pressureHost(root string) map[string]any {
	host := map[string]any{}
	var errs []string
	if meminfo, err := os.ReadFile(root + "/proc/meminfo"); err != nil {
		errs = append(errs, err.Error())
	} else {
		for _, line := range strings.Split(string(meminfo), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 3 && (fields[0] == "MemAvailable:" || fields[0] == "SwapFree:") {
				if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					host[strings.TrimSuffix(fields[0], ":")] = kb * 1024
				}
			}
		}
		for _, key := range []string{"MemAvailable", "SwapFree"} {
			if host[key] == nil {
				errs = append(errs, "/proc/meminfo lacks "+key)
			}
		}
	}
	for _, kind := range []string{"cpu", "io", "memory"} {
		path := root + "/proc/pressure/" + kind
		raw, err := os.ReadFile(path)
		if err == nil {
			host[kind], err = parsePSI(string(raw), hostPSIFields, kind != "cpu")
		}
		if err != nil {
			delete(host, kind)
			errs = append(errs, fmt.Sprintf("%s: %v", path, err))
		}
	}
	if len(errs) > 0 {
		host["error"] = strings.Join(errs, "; ")
	}
	return host
}

func pressureCgroups(base string) []map[string]any {
	cgroups := []map[string]any{}
	_ = filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(base, path)
		if rel != "." && strings.Count(rel, string(filepath.Separator)) >= pressureMaxDepth {
			return fs.SkipDir
		}
		if pool, ok := readCgroupPool(path); ok {
			pool["path"] = "/"
			if rel != "." {
				pool["path"] = "/" + filepath.ToSlash(rel)
			}
			cgroups = append(cgroups, pool)
		}
		return nil
	})
	return cgroups
}

// readCgroupPool returns false when the cgroup is small or a present file
// fails to read or parse; absent optional files are omitted.
func readCgroupPool(dir string) (map[string]any, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return nil, false
	}
	current, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || current < pressureMinCgroupBytes {
		return nil, false
	}
	pool := map[string]any{"memory.current": current}
	optional := func(name string, parse func(string) (any, error)) bool {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err != nil {
			return false
		}
		pool[name], err = parse(strings.TrimSpace(string(raw)))
		return err == nil
	}
	parseUint := func(raw string) (any, error) { return strconv.ParseUint(raw, 10, 64) }
	ok := optional("memory.max", func(raw string) (any, error) {
		if raw == "max" {
			return nil, nil
		}
		return parseUint(raw)
	}) && optional("memory.swap.current", parseUint) && optional("memory.events", parseMemoryEvents) &&
		optional("memory.pressure", func(raw string) (any, error) { return parsePSI(raw, cgroupMemoryPSIFields, true) }) &&
		optional("io.pressure", func(raw string) (any, error) { return parsePSI(raw, cgroupIOPSIFields, false) })
	return pool, ok
}

func parseMemoryEvents(raw string) (any, error) {
	events := map[string]uint64{}
	for _, line := range strings.Split(raw, "\n") {
		key, value, _ := strings.Cut(line, " ")
		if key == "high" || key == "max" || key == "oom" || key == "oom_kill" {
			count, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("memory.events %s: %w", key, err)
			}
			events[key] = count
		}
	}
	for _, key := range []string{"high", "max", "oom", "oom_kill"} {
		if _, ok := events[key]; !ok {
			return nil, fmt.Errorf("memory.events lacks %s", key)
		}
	}
	return events, nil
}

// parsePSI validates exactly what a sample records: the averages want lists
// for each line it names. Other lines and fields are ignored.
func parsePSI(raw string, want map[string][]string, requireFull bool) (map[string]map[string]float64, error) {
	values := map[string]map[string]float64{}
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		names, wanted := want[fields[0]]
		if !wanted {
			continue
		}
		avgs := map[string]float64{}
		for _, field := range fields[1:] {
			key, value, _ := strings.Cut(field, "=")
			if !slices.Contains(names, key) {
				continue
			}
			avg, err := strconv.ParseFloat(value, 64)
			if err != nil || math.IsNaN(avg) || math.IsInf(avg, 0) {
				return nil, fmt.Errorf("%s %s=%q is not a finite number", fields[0], key, value)
			}
			avgs[key] = avg
		}
		for _, key := range names {
			if _, ok := avgs[key]; !ok {
				return nil, fmt.Errorf("%s line lacks %s", fields[0], key)
			}
		}
		values[fields[0]] = avgs
	}
	if values["some"] == nil {
		return nil, errors.New("no some line")
	}
	if requireFull && values["full"] == nil {
		return nil, errors.New("no full line")
	}
	return values, nil
}

// prunePressure removes regular <date>.jsonl files in dir dated more than
// pressureKeepDays before now and skips a symlinked dir.
func prunePressure(dir string, now time.Time) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		fmt.Fprintf(os.Stderr, "pressure: %s is a symlink, skipping cleanup\n", dir)
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	midnight, _ := time.ParseInLocation(time.DateOnly, now.Format(time.DateOnly), now.Location())
	cutoff := midnight.AddDate(0, 0, -pressureKeepDays)
	for _, entry := range entries {
		date, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		day, err := time.ParseInLocation(time.DateOnly, date, now.Location())
		if !ok || err != nil || !day.Before(cutoff) || !entry.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
