package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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

// pressureSample reads host and cgroup memory under root ("" in production)
// and appends one JSON line to <state>/pressure/<date>.jsonl. Every step that
// can stall under memory or IO pressure (sampling, pruning, opening and
// locking the day file) runs in preparePressure and is abandoned when ctx
// expires. The append itself is one write that starts only before expiry and
// is never abandoned midway, so a timed-out run leaves no half line.
func pressureSample(ctx context.Context, root, state string, now time.Time) error {
	type prepared struct {
		day pressureDay
		err error
	}
	ready := make(chan prepared, 1)
	go func() {
		day, err := preparePressure(ctx, root, state, now)
		ready <- prepared{day, err}
	}()
	select {
	case p := <-ready:
		if p.err != nil {
			return p.err
		}
		return commitPressure(ctx, p.day)
	case <-ctx.Done():
		go func() {
			if p := <-ready; p.err == nil {
				_ = p.day.file.Close()
			}
		}()
		return ctx.Err()
	}
}

// pressureDay is the locked day file and the line to append to it.
type pressureDay struct {
	file *os.File
	size int64
	line []byte
}

func preparePressure(ctx context.Context, root, state string, now time.Time) (pressureDay, error) {
	line, err := pressureLine(ctx, root, now)
	if err != nil {
		return pressureDay{}, err
	}
	dir, err := openPressureDir(state)
	if err != nil {
		return pressureDay{}, err
	}
	err = prunePressure(ctx, dir, now)
	var day pressureDay
	if err == nil {
		day.file, day.size, err = lockDayFile(dir, now.Format(time.DateOnly)+".jsonl")
	}
	if err = errors.Join(err, dir.Close()); err != nil && day.file != nil {
		err = errors.Join(err, day.file.Close())
	}
	day.line = line
	return day, err
}

// commitPressure appends the line unless ctx has expired; a failed write is
// cut back to the size before it. Closing the file releases its lock. A write
// that outlasts ctx keeps its complete line but still reports the expiry.
func commitPressure(ctx context.Context, day pressureDay) error {
	err := ctx.Err()
	if err == nil {
		if _, err = day.file.Write(day.line); err != nil {
			err = errors.Join(err, day.file.Truncate(day.size))
		}
	}
	return errors.Join(err, day.file.Close(), ctx.Err())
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

// openPressureDir opens <state>/pressure, creating it if missing, and refuses
// a symlink there. Later steps resolve names inside the opened directory, so
// replacing the path afterwards cannot redirect an append or a removal.
func openPressureDir(state string) (*os.Root, error) {
	path := filepath.Join(state, "pressure")
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, err
	}
	link, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !link.IsDir() {
		return nil, fmt.Errorf("%s is not a real directory", path)
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	opened, err := dir.Stat(".")
	if err == nil && !os.SameFile(link, opened) {
		err = fmt.Errorf("%s was replaced while opening", path)
	}
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return dir, nil
}

// lockDayFile opens the regular file name in dir under an exclusive flock
// that lasts until the file is closed, cuts its torn tail and returns the
// size after the cut.
func lockDayFile(dir *os.Root, name string) (*os.File, int64, error) {
	file, err := dir.OpenFile(name, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, 0, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return nil, 0, errors.Join(err, file.Close())
	}
	size, err := cutTornTail(dir, name, file)
	if err != nil {
		return nil, 0, errors.Join(err, file.Close())
	}
	return file, size, nil
}

// cutTornTail checks that file is still the regular file name in dir, then
// cuts the bytes after its last newline: a torn line from a run killed inside
// write(2) by SIGKILL or the OOM killer.
func cutTornTail(dir *os.Root, name string, file *os.File) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if link, err := dir.Lstat(name); err != nil || !link.Mode().IsRegular() || !os.SameFile(info, link) {
		return 0, errors.Join(fmt.Errorf("%s is not a regular file in %s", name, dir.Name()), err)
	}
	size := info.Size()
	if size == 0 {
		return 0, nil
	}
	last := make([]byte, 1)
	if _, err := file.ReadAt(last, size-1); err != nil {
		return 0, err
	}
	if last[0] == '\n' {
		return size, nil
	}
	data := make([]byte, size)
	if _, err := file.ReadAt(data, 0); err != nil {
		return 0, err
	}
	size = int64(bytes.LastIndexByte(data, '\n') + 1)
	return size, file.Truncate(size)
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
			pool["path"] = "/"
			if rel != "." {
				pool["path"] = "/" + filepath.ToSlash(rel)
			}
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
				if math.IsNaN(avg) || math.IsInf(avg, 0) {
					return nil, fmt.Errorf("parse %s %s: non-finite", fields[0], key)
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
// before now and leaves every other file alone.
func prunePressure(ctx context.Context, dir *os.Root, now time.Time) error {
	entries, err := fs.ReadDir(dir.FS(), ".")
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
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := dir.Remove(entry.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
