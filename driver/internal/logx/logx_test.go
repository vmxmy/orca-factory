package logx

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	for _, key := range []string{"Authorization", "x_api_key", "APIKEY", "access_token", "Password", "client_secret"} {
		var b bytes.Buffer
		New("test", &b).With(key, "private").Info("hello", slog.Group("nested", slog.String(key, "private")))
		if strings.Contains(b.String(), "private") || !strings.Contains(b.String(), "[REDACTED]") {
			t.Fatalf("unredacted %s: %s", key, &b)
		}
	}
	for _, prefix := range []string{"lin_api_", "ghp_", "gho_", "sk-"} {
		var b bytes.Buffer
		New("test", &b).Info("hello", "value", prefix+"private", "args", []string{prefix + "private"},
			"phase", "task-list", "repo", "orca-factory", "err", "disk-full",
			"detail", "request failed: "+prefix+"private+retry", "identifier", "project_"+prefix+"public")
		if strings.Contains(b.String(), prefix+"private") {
			t.Fatalf("unredacted value: %s", &b)
		}
		var row map[string]any
		if err := json.Unmarshal(b.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		if row["component"] != "test" || row["level"] != "INFO" || row["time"] == nil {
			t.Fatalf("missing fields: %v", row)
		}
		for key, want := range map[string]string{
			"value": "[REDACTED]", "phase": "task-list", "repo": "orca-factory", "err": "disk-full",
			"detail": "request failed: [REDACTED]+retry", "identifier": "project_" + prefix + "public",
		} {
			if row[key] != want {
				t.Fatalf("%s: got %q, want %q; output: %s", key, row[key], want, &b)
			}
		}
		if got := row["args"].([]any)[0]; got != "[REDACTED]" {
			t.Fatalf("args: got %q, want redaction", got)
		}
	}
}

func TestRotate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "test.log")
	w, err := RotatingFile(path, 4, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"aaaa", "bbbb", "cccc", "dddd"} {
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for suffix, want := range map[string]string{"": "dddd", ".1": "cccc", ".2": "bbbb"} {
		b, err := os.ReadFile(path + suffix)
		if err != nil || string(b) != want {
			t.Fatalf("%s: %q %v", suffix, b, err)
		}
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("extra archive: %v", err)
	}
	w, err = RotatingFile(path, 4, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := w.Write([]byte("eeee")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path + ".1")
	if err != nil || string(b) != "dddd" {
		t.Fatalf("reopen: %q %v", b, err)
	}
}
