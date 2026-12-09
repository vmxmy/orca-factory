package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vmxmy/orca-factory/driver/internal/projects"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
)

// writeExecutable writes an executable stand-in script.
func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestFactoryCheckerThreeStates is OF-53's check contract: exit 0 is in
// step, exit 3 is core behind with the BEHIND files, any other exit is a
// failed check.
func TestFactoryCheckerThreeStates(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		behind       []string
		failed       bool
	}{
		{"in step", "echo 'check: ok       gate.sh'\nexit 0\n", nil, false},
		{"behind", "echo 'check: ok       gate.sh'\necho 'check: BEHIND   install.sh'\necho 'check: BEHIND   roles/onboard.md'\nexit 3\n", []string{"install.sh", "roles/onboard.md"}, false},
		{"modified", "echo 'check: BEHIND   install.sh'\necho 'check: DIFFERS  gate.sh'\nexit 1\n", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := t.TempDir()
			repo := t.TempDir()
			argsFile := filepath.Join(factory, "args")
			writeExecutable(t, filepath.Join(factory, "bin", "orca-factory"), fmt.Sprintf("printf '%%s\\n' \"$*\" > %q\n%s", argsFile, tc.script))
			behind, err := factoryChecker(factory)(context.Background(), repo)
			if (err != nil) != tc.failed || !slices.Equal(behind, tc.behind) {
				t.Fatalf("behind=%v err=%v, want behind=%v failed=%v", behind, err, tc.behind, tc.failed)
			}
			got, readErr := os.ReadFile(argsFile)
			if readErr != nil || strings.TrimSpace(string(got)) != "check --ref origin/main "+repo {
				t.Fatalf("args=%q err=%v, want check --ref origin/main %s", string(got), readErr, repo)
			}
		})
	}
}

// coreSyncFixture is a target repository cloned from a local bare origin, a
// factory checkout whose bin/orca-factory stand-in rewrites one core file
// (and one file outside scripts/agent-gates/), and a gh stand-in on PATH
// that answers `pr list` from prList, `pr list --head` with the sync PR once
// `pr create` succeeded, fails `pr create` while createFails exists, and
// records every call.
type coreSyncFixture struct {
	origin, repo, factory, ghLog, prList string
	prView, prChecks, merged             string
	created, createFails                 string
	requiredNone                         string
	syncer                               *coreSyncer
}

const sameRepoFields = `"isCrossRepository":false,"headRepository":{"name":"repo"},"headRepositoryOwner":{"login":"example"}`

func newCoreSyncFixture(t *testing.T) coreSyncFixture {
	t.Helper()
	root := t.TempDir()
	f := coreSyncFixture{origin: filepath.Join(root, "origin.git"), repo: filepath.Join(root, "repo"), factory: filepath.Join(root, "factory"), ghLog: filepath.Join(root, "gh.log"), prList: filepath.Join(root, "pr-list.json"), prView: filepath.Join(root, "pr-view.json"), prChecks: filepath.Join(root, "pr-checks.json"), merged: filepath.Join(root, "merged"), created: filepath.Join(root, "created"), createFails: filepath.Join(root, "create-fails"), requiredNone: filepath.Join(root, "required-none")}
	t.Setenv("AGENT_DRIVER_STATE_ROOT", filepath.Join(root, "state"))
	for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(key, "t")
	}
	for _, key := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(key, "t@example.com")
	}
	gitIn(t, root, "init", "--quiet", "--bare", "-b", "main", f.origin)
	gitIn(t, root, "clone", "--quiet", f.origin, f.repo)
	writeExecutable(t, filepath.Join(f.repo, "scripts", "agent-gates", "install.sh"), "echo old\n")
	gitIn(t, f.repo, "add", ".")
	gitIn(t, f.repo, "commit", "--quiet", "-m", "init")
	gitIn(t, f.repo, "push", "--quiet", "origin", "HEAD:main")

	writeExecutable(t, filepath.Join(f.factory, "bin", "orca-factory"), `[ "$1" = update ] || exit 9
printf '#!/bin/sh\necho new\n' > "$2/scripts/agent-gates/install.sh"
echo stray > "$2/outside.txt"
`)
	gitIn(t, root, "init", "--quiet", "-b", "main", f.factory)
	gitIn(t, f.factory, "add", "--force", ".")
	gitIn(t, f.factory, "commit", "--quiet", "-m", "factory")

	bin := filepath.Join(root, "bin")
	writeExecutable(t, filepath.Join(bin, "gh"), `printf '%s\n' "$*" >> `+f.ghLog+`
case "$1 $2" in
"pr list") case "$*" in
	*--head*)
		prev=; for a; do [ "$prev" = --head ] && head=$a; prev=$a; done
		if [ -e `+f.created+` ]; then echo "[{\"number\":9,\"state\":\"OPEN\",\"headRefName\":\"$head\",`+strings.ReplaceAll(sameRepoFields, `"`, `\"`)+`}]"; else echo '[]'; fi ;;
	*) cat `+f.prList+` ;;
	esac ;;
"pr create") [ -e `+f.createFails+` ] && { echo 'HTTP 502' >&2; exit 1; }
	touch `+f.created+`; echo https://github.com/example/repo/pull/9 ;;
"pr close") ;;
"pr view") if [ -e `+f.merged+` ]; then echo '{"state":"MERGED",`+sameRepoFields+`}'; else cat `+f.prView+`; fi ;;
"pr checks") case "$*" in *--required*) [ -e `+f.requiredNone+` ] && { cat `+recordedPath(t, "gh-pr-checks-required-none.stderr")+` >&2; exit "$(cat `+recordedPath(t, "gh-pr-checks-required-none.exit")+`)"; } ;; esac
	cat `+f.prChecks+`
	grep -q '"pending"' `+f.prChecks+` && exit 8
	grep -q '"fail"' `+f.prChecks+` && exit 1
	exit 0 ;;
"pr merge") touch `+f.merged+` ;;
*) exit 9 ;;
esac
`)
	if err := os.WriteFile(f.prList, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.prView, []byte(`{"state":"MERGED",`+sameRepoFields+`}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.syncer = &coreSyncer{factoryRoot: f.factory, cacheDir: filepath.Join(root, "cache")}
	return f
}

func (f coreSyncFixture) project() projects.Project {
	return projects.Project{Path: f.repo, Remote: "github.com/example/repo", CoreBehind: []string{"install.sh"}}
}

func (f coreSyncFixture) prCreates(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(f.ghLog)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(b), "pr create")
}

// TestCoreSyncOpensOnePRPerFactoryVersion is OF-53: a lagging project gets
// one sync branch at origin/main carrying only scripts/agent-gates/ changes
// from `orca-factory update`, one `gh pr create`, and no leftover worktree or
// local branch; a second sync for the same factory version opens nothing.
func TestCoreSyncOpensOnePRPerFactoryVersion(t *testing.T) {
	f := newCoreSyncFixture(t)
	branch := "chore/orca-factory-core-sync-" + gitIn(t, f.factory, "rev-parse", "--short", "HEAD")
	for range 2 {
		if err := f.syncer.sync(context.Background(), f.project()); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.prCreates(t); n != 1 {
		t.Fatalf("pr create called %d times, want once", n)
	}
	files := gitIn(t, f.origin, "diff", "--name-only", "main", branch)
	if files != "scripts/agent-gates/install.sh" {
		t.Fatalf("sync branch changed %q, want only the core file", files)
	}
	if got := gitIn(t, f.origin, "show", branch+":scripts/agent-gates/install.sh"); !strings.Contains(got, "echo new") {
		t.Fatalf("install.sh=%q", got)
	}
	worktree := filepath.Join(f.syncer.cacheDir, "orca-factory", "core-sync", "github.com_example_repo")
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree still present: %v", err)
	}
	if local := gitIn(t, f.repo, "branch", "--list", branch); local != "" {
		t.Fatalf("local branch left behind: %q", local)
	}
}

// TestCoreSyncSupersedesOlderSyncPR: an unmerged sync PR from an earlier
// factory version is closed with its branch, so the project is not stuck on
// stale core while nobody merges it; the current version still opens once.
func TestCoreSyncSupersedesOlderSyncPR(t *testing.T) {
	f := newCoreSyncFixture(t)
	if err := os.WriteFile(f.prList, []byte(`[{"number":7,"headRefName":"chore/orca-factory-core-sync-0ld5a1",`+sameRepoFields+`},{"number":8,"headRefName":"feature/x",`+sameRepoFields+`}]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.syncer.sync(context.Background(), f.project()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	if log := string(b); !strings.Contains(log, "pr close 7 --delete-branch") || strings.Contains(log, "pr close 8") {
		t.Fatalf("gh calls %q", log)
	}
	if n := f.prCreates(t); n != 1 {
		t.Fatalf("pr create called %d times, want once", n)
	}
}

// TestCoreSyncAutoMerge is OF-133: once the current factory version's sync PR
// touches only scripts/agent-gates/, every required check has passed and it
// is mergeable, the next sync squash-merges it at the checked head and reads
// back MERGED; any unmet condition leaves it open with an error (WARN, retry
// on the next discovery), and an already merged PR is a no-op.
func TestCoreSyncAutoMerge(t *testing.T) {
	const passed = `[{"name":"go","bucket":"pass"},{"name":"gate","bucket":"pass"}]`
	for _, tc := range []struct {
		name, files, checks, head string
		changed                   int
		merge                     bool
	}{
		{"all conditions met", `[{"path":"scripts/agent-gates/install.sh"}]`, passed, sameRepoFields, 1, true},
		{"file outside agent-gates", `[{"path":"scripts/agent-gates/install.sh"},{"path":"outside.txt"}]`, passed, sameRepoFields, 2, false},
		{"check not passed", `[{"path":"scripts/agent-gates/install.sh"}]`, `[{"name":"go","bucket":"pass"},{"name":"gate","bucket":"fail"}]`, sameRepoFields, 1, false},
		{"no required checks", `[{"path":"scripts/agent-gates/install.sh"}]`, `[]`, sameRepoFields, 1, false},
		{"fork head", `[{"path":"scripts/agent-gates/install.sh"}]`, passed, `"isCrossRepository":true,"headRepository":{"name":"repo"},"headRepositoryOwner":{"login":"forker"}`, 1, false},
		{"head repository differs", `[{"path":"scripts/agent-gates/install.sh"}]`, passed, `"isCrossRepository":false,"headRepository":{"name":"repo"},"headRepositoryOwner":{"login":"other"}`, 1, false},
		{"file list truncated", `[{"path":"scripts/agent-gates/install.sh"}]`, passed, sameRepoFields, 101, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoreSyncFixture(t)
			if err := f.syncer.sync(context.Background(), f.project()); err != nil {
				t.Fatal(err)
			}
			branch := "chore/orca-factory-core-sync-" + gitIn(t, f.factory, "rev-parse", "--short", "HEAD")
			view := fmt.Sprintf(`{"number":9,"state":"OPEN","headRefName":%q,"headRefOid":"abc123","mergeable":"MERGEABLE",%s,"changedFiles":%d,"files":%s}`+"\n", branch, tc.head, tc.changed, tc.files)
			if err := os.WriteFile(f.prView, []byte(view), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.prChecks, []byte(tc.checks+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			err := f.syncer.sync(context.Background(), f.project())
			b, readErr := os.ReadFile(f.ghLog)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !tc.merge {
				if err == nil || strings.Contains(string(b), "pr merge") {
					t.Fatalf("err=%v gh calls %q, want no merge and an error", err, b)
				}
				return
			}
			if err != nil || strings.Count(string(b), "pr merge 9 --squash --match-head-commit abc123") != 1 {
				t.Fatalf("err=%v gh calls %q, want one squash merge at the checked head", err, b)
			}
			if err := f.syncer.sync(context.Background(), f.project()); err != nil {
				t.Fatalf("sync after merge: %v", err)
			}
			if b, _ := os.ReadFile(f.ghLog); strings.Count(string(b), "pr merge") != 1 {
				t.Fatalf("merged PR merged again: %q", b)
			}
		})
	}
}

func recordedPath(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "testdata", "recorded", name))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// TestCoreSyncAutoMergeWithoutRequiredChecks is OF-168: when the base branch
// requires no checks, `gh pr checks --required` exits 1 (recorded from
// ziikoo-control-plane #253) and the PR's full check list decides instead:
// all passed or skipped merges, pending waits for CI without an error, and
// no checks at all stays unmerged with an error.
func TestCoreSyncAutoMergeWithoutRequiredChecks(t *testing.T) {
	recorded, err := os.ReadFile(recordedPath(t, "gh-pr-checks-all-pass.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, checks  string
		merge, failed bool
	}{
		{"all passed", strings.Replace(string(recorded), `{"bucket":"pass","name":"go-image"}`, `{"bucket":"skipping","name":"go-image"}`, 1), true, false},
		{"pending", `[{"bucket":"pass","name":"gate"},{"bucket":"pending","name":"go"}]`, false, false},
		{"no checks", `[]`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoreSyncFixture(t)
			if err := f.syncer.sync(context.Background(), f.project()); err != nil {
				t.Fatal(err)
			}
			branch := "chore/orca-factory-core-sync-" + gitIn(t, f.factory, "rev-parse", "--short", "HEAD")
			view := fmt.Sprintf(`{"number":9,"state":"OPEN","headRefName":%q,"headRefOid":"abc123","mergeable":"MERGEABLE",%s,"changedFiles":1,"files":[{"path":"scripts/agent-gates/install.sh"}]}`+"\n", branch, sameRepoFields)
			for path, body := range map[string]string{f.prView: view, f.prChecks: tc.checks + "\n", f.requiredNone: ""} {
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var logs strings.Builder
			ctx := runx.WithLogger(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)))
			err := f.syncer.sync(ctx, f.project())
			b, readErr := os.ReadFile(f.ghLog)
			if readErr != nil {
				t.Fatal(readErr)
			}
			merged := strings.Contains(string(b), "pr merge 9 --squash --match-head-commit abc123")
			if merged != tc.merge || (err != nil) != tc.failed {
				t.Fatalf("merged=%t err=%v, want merged=%t failed=%t; gh calls %q", merged, err, tc.merge, tc.failed, b)
			}
			if tc.name == "pending" && !strings.Contains(logs.String(), "等待 CI") {
				t.Fatalf("logs %q, want 等待 CI", logs.String())
			}
		})
	}
}

// TestCoreSyncAutoMergeIgnoresForkPR: gh matches PRs by head branch name only,
// so a fork PR named like this or an older version's sync branch is neither
// the existing sync PR nor closed as superseded; the real sync PR still opens.
func TestCoreSyncAutoMergeIgnoresForkPR(t *testing.T) {
	f := newCoreSyncFixture(t)
	branch := "chore/orca-factory-core-sync-" + gitIn(t, f.factory, "rev-parse", "--short", "HEAD")
	fork := `"isCrossRepository":true,"headRepository":{"name":"repo"},"headRepositoryOwner":{"login":"forker"}`
	list := fmt.Sprintf(`[{"number":5,"headRefName":%q,%s},{"number":6,"headRefName":"chore/orca-factory-core-sync-0ld5a1",%s}]`+"\n", branch, fork, fork)
	if err := os.WriteFile(f.prList, []byte(list), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.syncer.sync(context.Background(), f.project()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	if log := string(b); strings.Contains(log, "pr close") || strings.Contains(log, "pr merge") || f.prCreates(t) != 1 {
		t.Fatalf("gh calls %q, want the sync PR opened and no fork PR closed or merged", log)
	}
}

// TestCoreSyncAutoMergeWarnsOncePerReason: a sync PR that stays unmergeable
// for the same reason is reported once, not on every discovery; a new reason
// is reported again.
func TestCoreSyncAutoMergeWarnsOncePerReason(t *testing.T) {
	f := newCoreSyncFixture(t)
	if err := f.syncer.sync(context.Background(), f.project()); err != nil {
		t.Fatal(err)
	}
	branch := "chore/orca-factory-core-sync-" + gitIn(t, f.factory, "rev-parse", "--short", "HEAD")
	view := fmt.Sprintf(`{"number":9,"state":"OPEN","headRefName":%q,"headRefOid":"abc123","mergeable":"MERGEABLE",%s,"changedFiles":1,"files":[{"path":"scripts/agent-gates/install.sh"}]}`+"\n", branch, sameRepoFields)
	if err := os.WriteFile(f.prView, []byte(view), 0o644); err != nil {
		t.Fatal(err)
	}
	var reported []bool
	for _, checks := range []string{`[{"name":"go","bucket":"fail"}]`, `[{"name":"go","bucket":"fail"}]`, `[{"name":"gate","bucket":"fail"}]`} {
		if err := os.WriteFile(f.prChecks, []byte(checks+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		reported = append(reported, f.syncer.sync(context.Background(), f.project()) != nil)
	}
	if !slices.Equal(reported, []bool{true, false, true}) {
		t.Fatalf("reported=%v, want the repeated failure reason reported once", reported)
	}
}

// TestCoreSyncRecreatesMissingPR is OF-159: a sync branch pushed while
// `gh pr create` failed gets its PR on a later discovery, the repeated create
// failure is reported once, and once the PR exists it is not created again.
func TestCoreSyncRecreatesMissingPR(t *testing.T) {
	f := newCoreSyncFixture(t)
	if err := os.WriteFile(f.createFails, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var reported []bool
	for range 3 {
		reported = append(reported, f.syncer.sync(context.Background(), f.project()) != nil)
	}
	if !slices.Equal(reported, []bool{true, true, false}) || f.prCreates(t) != 3 {
		t.Fatalf("reported=%v creates=%d, want each failed create attempted and the repeated reason reported once", reported, f.prCreates(t))
	}
	if err := os.Remove(f.createFails); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.syncer.sync(context.Background(), f.project()); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.prCreates(t); n != 4 {
		t.Fatalf("pr create called %d times, want the missing PR created once", n)
	}
}

// TestCoreRestoreOpensPRWithoutMerge is OF-771: a repository rejected for
// local core edits gets a recovery PR carrying only scripts/agent-gates/
// changes, recreated on a later pass if `gh pr create` initially failed, and
// never merged, checked, viewed, or closed by the driver; an existing open
// recovery PR from any factory version stops new PRs without being closed.
func TestCoreRestoreOpensPRWithoutMerge(t *testing.T) {
	f := newCoreSyncFixture(t)
	r := projects.Rejection{
		Path:         f.repo,
		Remote:       "github.com/example/repo",
		Reason:       projects.ReasonCoreModified,
		CoreModified: []string{"install.sh"},
	}
	branch := "chore/orca-factory-core-restore-" + gitIn(t, f.factory, "rev-parse", "--short", "HEAD")

	if err := os.WriteFile(f.createFails, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.syncer.restore(context.Background(), r); err == nil {
		t.Fatal("restore succeeded while pr create failed, want error")
	}
	if files := gitIn(t, f.origin, "diff", "--name-only", "main", branch); files != "scripts/agent-gates/install.sh" {
		t.Fatalf("restore branch changed %q, want only scripts/agent-gates/install.sh", files)
	}

	view := fmt.Sprintf(`{"number":9,"state":"OPEN","headRefName":%q,"headRefOid":"abc123","mergeable":"MERGEABLE",%s,"changedFiles":1,"files":[{"path":"scripts/agent-gates/install.sh"}]}`+"\n", branch, sameRepoFields)
	if err := os.WriteFile(f.prView, []byte(view), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.prChecks, []byte(`[{"name":"go","bucket":"pass"},{"name":"gate","bucket":"pass"}]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.createFails); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.syncer.restore(context.Background(), r); err != nil {
			t.Fatalf("restore after create recovery: %v", err)
		}
	}

	b, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	for _, want := range []string{
		"pr create --head " + branch + " --base main",
		"- `scripts/agent-gates/install.sh` +1 -1",
		"driver 不会自动合并本 PR",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("gh log missing %q:\n%s", want, log)
		}
	}
	if n := f.prCreates(t); n != 2 {
		t.Fatalf("pr create called %d times, want 2 (1 failed + 1 recreated)", n)
	}
	for _, forbidden := range []string{"pr merge", "pr checks", "pr view"} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("gh log must not contain %q:\n%s", forbidden, log)
		}
	}

	f2 := newCoreSyncFixture(t)
	if err := os.WriteFile(f2.prList, []byte(`[{"number":7,"state":"OPEN","headRefName":"chore/orca-factory-core-restore-0ld5a1",`+sameRepoFields+`}]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2 := projects.Rejection{
		Path:         f2.repo,
		Remote:       "github.com/example/repo",
		Reason:       projects.ReasonCoreModified,
		CoreModified: []string{"install.sh"},
	}
	if err := f2.syncer.restore(context.Background(), r2); err != nil {
		t.Fatalf("restore with existing open recovery PR: %v", err)
	}
	if n := f2.prCreates(t); n != 0 {
		t.Fatalf("pr create called %d times with existing open recovery PR, want 0", n)
	}
	b2, err := os.ReadFile(f2.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b2), "pr close") {
		t.Fatalf("gh log must not contain pr close:\n%s", b2)
	}
}

// TestCoreRestoreRecordedPRListAndNumstat replays OF-771's recorded outputs:
// the real open `gh pr list` of vmxmy/orca-factory holding a same-repo
// recovery PR (#833) stops restore, while the same list without recovery
// heads, or read for another owner, does not; the real `git show --numstat`
// of a core sync commit becomes one `+<added> -<deleted>` line per file.
func TestCoreRestoreRecordedPRListAndNumstat(t *testing.T) {
	recorded, err := os.ReadFile(recordedPath(t, "gh-pr-list-open-core-restore.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err := json.Unmarshal(recorded, &rows); err != nil {
		t.Fatal(err)
	}
	withoutRestore := slices.DeleteFunc(slices.Clone(rows), func(row map[string]any) bool {
		head, _ := row["headRefName"].(string)
		return strings.HasPrefix(head, coreRestoreBranchPrefix)
	})
	if len(withoutRestore) != len(rows)-1 {
		t.Fatalf("recorded list has %d recovery PRs, want 1", len(rows)-len(withoutRestore))
	}
	filtered, err := json.Marshal(withoutRestore)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, remote string
		list         []byte
		creates      int
	}{
		{"same-repo recovery PR open", "github.com/vmxmy/orca-factory", recorded, 0},
		{"only other same-repo PRs open", "github.com/vmxmy/orca-factory", filtered, 1},
		{"recovery PR from another owner", "github.com/other/orca-factory", recorded, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoreSyncFixture(t)
			if err := os.WriteFile(f.prList, tc.list, 0o644); err != nil {
				t.Fatal(err)
			}
			r := projects.Rejection{Path: f.repo, Remote: tc.remote, Reason: projects.ReasonCoreModified, CoreModified: []string{"install.sh"}}
			if err := f.syncer.restore(context.Background(), r); err != nil {
				t.Fatal(err)
			}
			if n := f.prCreates(t); n != tc.creates {
				t.Fatalf("pr create called %d times, want %d", n, tc.creates)
			}
		})
	}

	numstat, err := os.ReadFile(recordedPath(t, "git-show-numstat-core-sync.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"- `scripts/agent-gates/install.sh` +2 -9",
		"- `scripts/agent-gates/issues.sh` +1 -1",
		"- `scripts/agent-gates/issues.test.sh` +14 -6",
	}
	if got := formatNumstat(strings.TrimSpace(string(numstat))); !slices.Equal(got, want) {
		t.Fatalf("formatNumstat(recorded) = %q, want %q", got, want)
	}
}
