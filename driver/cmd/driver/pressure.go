package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	pressureMinCgroupBytes = 256 << 20
	pressureMaxDepth       = 7
	pressureKeepDays       = 8
	pressureDeadline       = 20 * time.Second
)

func init() { Register("pressure", pressure) }

// pressure appends one sample per run; the systemd timer runs it every minute.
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
	ctx, cancel := context.WithTimeout(context.Background(), pressureDeadline)
	defer cancel()
	if err := pressureSample(ctx, "", state, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "pressure:", err)
		return 1
	}
	return 0
}

// pressureSample reads host and cgroup memory under root ("" in production),
// appends one JSON line to <state>/pressure/<date>.jsonl and prunes old days.
// Reading runs in a goroutine so the deadline can interrupt a stuck read;
// the append runs here, so returning never races a write in flight.
func pressureSample(ctx context.Context, root, state string, now time.Time) error {
	type sample struct {
		line []byte
		err  error
	}
	result := make(chan sample, 1)
	go func() {
		line, err := pressureLine(ctx, root, now)
		result <- sample{line, err}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case got := <-result:
		if got.err != nil {
			return got.err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return appendPressure(state, now, got.line)
	}
}

func pressureLine(ctx context.Context, root string, now time.Time) ([]byte, error) {
	cgroups, err := pressureCgroups(ctx, root+"/sys/fs/cgroup")
	if err != nil {
		return nil, err
	}
	line, err := json.Marshal(map[string]any{"time": now.Format(time.RFC3339), "host": pressureHost(root), "cgroups": cgroups})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// appendPressure truncates a partial write so the file never keeps half a line.
func appendPressure(state string, now time.Time, line []byte) error {
	dir := filepath.Join(state, "pressure")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, now.Format(time.DateOnly)+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close())
	}
	if _, err := file.Write(line); err != nil {
		return errors.Join(err, file.Truncate(info.Size()), file.Close())
	}
	if err := file.Close(); err != nil {
		return err
	}
	return prunePressure(dir, now)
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
		values, err := readPSI(root + "/proc/pressure/" + kind)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		host[kind] = values
	}
	if len(errs) > 0 {
		host["error"] = strings.Join(errs, "; ")
	}
	return host
}

func pressureCgroups(ctx context.Context, base string) ([]map[string]any, error) {
	cgroups := []map[string]any{}
	err := filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil || !entry.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(base, path)
		if rel != "." && strings.Count(rel, string(filepath.Separator)) >= pressureMaxDepth {
			return fs.SkipDir
		}
		if pool, ok := readCgroupPool(path); ok {
			pool["path"] = "/" + strings.TrimPrefix(filepath.ToSlash(rel), ".")
			cgroups = append(cgroups, pool)
		}
		return nil
	})
	return cgroups, err
}

// readCgroupPool returns false when the cgroup is small or any present file
// fails to read or parse; absent optional files are omitted.
func readCgroupPool(dir string) (map[string]any, bool) {
	current, err := readUintFile(filepath.Join(dir, "memory.current"))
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
		value, err := parse(string(raw))
		pool[name] = value
		return err == nil
	}
	ok := optional("memory.max", func(raw string) (any, error) {
		if strings.TrimSpace(raw) == "max" {
			return nil, nil
		}
		return strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	}) && optional("memory.swap.current", func(raw string) (any, error) {
		return strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	}) && optional("memory.events", parseMemoryEvents) && optional("memory.pressure", func(raw string) (any, error) {
		values, err := parsePSI(raw)
		if full := values["full"]; full != nil {
			delete(full, "avg60")
		}
		return values, err
	}) && optional("io.pressure", func(raw string) (any, error) {
		values, err := parsePSI(raw)
		delete(values, "full")
		return values, err
	})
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
	return events, nil
}

func readPSI(path string) (map[string]map[string]float64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	values, err := parsePSI(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return values, nil
}

// parsePSI keeps avg10 and avg60 of each "some" and "full" line.
func parsePSI(raw string) (map[string]map[string]float64, error) {
	values := map[string]map[string]float64{}
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || (fields[0] != "some" && fields[0] != "full") {
			continue
		}
		avgs := map[string]float64{}
		for _, field := range fields[1:] {
			key, value, _ := strings.Cut(field, "=")
			if key == "avg10" || key == "avg60" {
				avg, err := strconv.ParseFloat(value, 64)
				if err != nil {
					return nil, fmt.Errorf("parse %s %s: %w", fields[0], key, err)
				}
				avgs[key] = avg
			}
		}
		values[fields[0]] = avgs
	}
	if values["some"] == nil {
		return nil, errors.New("no some line")
	}
	return values, nil
}

func readUintFile(path string) (uint64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
}

// prunePressure removes <date>.jsonl files dated more than pressureKeepDays
// before now; other files are left alone.
func prunePressure(dir string, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	today, _ := time.ParseInLocation(time.DateOnly, now.Format(time.DateOnly), now.Location())
	cutoff := today.AddDate(0, 0, -pressureKeepDays)
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		day, err := time.ParseInLocation(time.DateOnly, name, now.Location())
		if err != nil || !day.Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
