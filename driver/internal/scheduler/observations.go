package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
)

const (
	automationReadBackoff = 10 * time.Minute
	automationListReuse   = 30 * time.Second
)

var errIncompleteAutomations = errors.New("incomplete automation list")

type automationRow struct {
	Enabled    *bool                            `json:"enabled"`
	RunContext struct{ Path, ProjectID string } `json:"runContext"`
	// workspaceRoots is set only for an automation that names no repository
	// and runs in a folder workspace.
	workspaceRoots []string
}

var automationCacheMu sync.Mutex

func (r *Runtime) cachedAutomationList(now time.Time) ([]automationRow, bool) {
	automationCacheMu.Lock()
	defer automationCacheMu.Unlock()
	if !r.automationCached || now.Before(r.automationReadAt) || now.Sub(r.automationReadAt) >= automationListReuse {
		return nil, false
	}
	return r.automationList, true
}

func (r *Runtime) cacheAutomationList(now time.Time, rows []automationRow) {
	automationCacheMu.Lock()
	defer automationCacheMu.Unlock()
	r.automationList = rows
	r.automationReadAt = now
	r.automationCached = true
}

func automationDisabled(rows []automationRow, repo config.Repository) bool {
	for _, row := range rows {
		matches := row.RunContext.Path != "" && filepath.Clean(row.RunContext.Path) == filepath.Clean(repo.Path)
		project := repo.Env["AGENT_GH_REPO"]
		if project != "" && row.RunContext.ProjectID == "github:"+project {
			matches = true
		}
		for _, root := range row.workspaceRoots {
			matches = matches || overlaps(root, repo.Path)
		}
		unknown := row.RunContext.Path == "" && row.RunContext.ProjectID == "" && row.workspaceRoots == nil
		if (matches || unknown) && (row.Enabled == nil || *row.Enabled) {
			return false
		}
	}
	return true
}

// overlaps reports whether the resolved directory root is, contains or lies in
// repo. A repo that cannot be resolved counts as overlapping.
func overlaps(root, repo string) bool {
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return true
	}
	within := func(dir, path string) bool {
		rel, err := filepath.Rel(dir, path)
		return err != nil || filepath.IsLocal(rel)
	}
	return within(root, repo) || within(repo, root)
}

// folderWorkspaceID returns the folder workspace of an automation that
// explicitly names no repository, or "" for any other or incomplete row.
func folderWorkspaceID(row map[string]json.RawMessage) string {
	if string(row["projectId"]) != `""` || string(row["runContext"]) != "null" || string(row["sourceContext"]) != "null" {
		return ""
	}
	var id string
	if json.Unmarshal(row["workspaceId"], &id) != nil || !strings.HasPrefix(id, "folder:") {
		return ""
	}
	return id
}

// folderRoots returns the resolved folder and, inside a linked worktree, its
// git directory, which lies in the main checkout.
func folderRoots(folder string) ([]string, error) {
	folder, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return nil, err
	}
	for dir := folder; ; dir = filepath.Dir(dir) {
		marker := filepath.Join(dir, ".git")
		info, err := os.Stat(marker)
		if errors.Is(err, os.ErrNotExist) && dir != filepath.Dir(dir) {
			continue
		}
		if errors.Is(err, os.ErrNotExist) || err == nil && info.IsDir() {
			return []string{folder}, nil
		}
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(marker)
		if err != nil {
			return nil, err
		}
		gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
		if !ok {
			return nil, fmt.Errorf("invalid git file %s", marker)
		}
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(dir, gitDir)
		}
		if gitDir, err = filepath.EvalSymlinks(gitDir); err != nil {
			return nil, err
		}
		return []string{folder, gitDir}, nil
	}
}

// readAutomations lists the automations and locates the folder workspaces of
// the enabled ones that name no repository. A folder it cannot locate fails
// the read: the automation may run in any repository.
func (r *Runtime) readAutomations(ctx context.Context) ([]automationRow, error) {
	receipt, err := r.Orca.AutomationsList(ctx)
	if err != nil {
		return nil, err
	}
	var rows []automationRow
	var fields []map[string]json.RawMessage
	raw, ok := receipt["automations"]
	if !ok || string(raw) == "null" || json.Unmarshal(raw, &rows) != nil || json.Unmarshal(raw, &fields) != nil {
		return nil, errIncompleteAutomations
	}
	for i := range rows {
		id := folderWorkspaceID(fields[i])
		if id == "" || rows[i].Enabled == nil || !*rows[i].Enabled {
			continue
		}
		folder, err := r.Orca.FolderWorkspacePath(ctx, id)
		if err == nil {
			rows[i].workspaceRoots, err = folderRoots(folder)
		}
		if err != nil {
			return nil, fmt.Errorf("automation folder workspace: %w", err)
		}
	}
	return rows, nil
}

func (r *Runtime) AutomationDisabled(ctx context.Context, repo config.Repository) (bool, error) {
	if err := r.refused[repo.Path]; err != nil {
		return false, err
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	var cached struct {
		Error     string
		ExpiresAt time.Time
	}
	path := ""
	if r.StateRoot != "" {
		hashPath := fmt.Sprintf("%x", sha256.Sum256([]byte(repo.Path)))[:16]
		path = filepath.Join(r.StateRoot, "automations-refused", hashPath)
		data, err := os.ReadFile(path)
		if err == nil && json.Unmarshal(data, &cached) == nil && now.Before(cached.ExpiresAt) && cached.ExpiresAt.Sub(now) <= automationReadBackoff {
			return false, errors.New(cached.Error)
		}
	}
	if rows, ok := r.cachedAutomationList(now); ok {
		return automationDisabled(rows, repo), nil
	}
	rows, err := r.readAutomations(ctx)
	if err != nil && !errors.Is(err, errIncompleteAutomations) {
		err = fmt.Errorf("automation read failed: %w", err)
		if path != "" && ctx.Err() == nil {
			cached.Error, cached.ExpiresAt = err.Error(), now.Add(automationReadBackoff)
			data, _ := json.Marshal(cached)
			if os.MkdirAll(filepath.Dir(path), 0700) == nil {
				_ = os.WriteFile(path, data, 0600)
			}
		}
		return false, err
	}
	if path != "" {
		_ = os.Remove(path)
	}
	if err != nil {
		return false, err
	}
	r.cacheAutomationList(now, rows)
	return automationDisabled(rows, repo), nil
}

// A successful complete terminal enumeration provides positive absence proof.
// A rejected terminal-show command cannot distinguish absence from read failure.
func (r *Runtime) TerminalAbsent(ctx context.Context, t Ticket) (bool, error) {
	if t.Terminal == "" {
		return false, errors.New("executor terminal unknown")
	}
	if !filepath.IsAbs(r.OrcaPath) {
		return false, errors.New("orca path must be absolute")
	}
	raw, err := r.command(ctx, "", r.OrcaPath, "terminal", "list", "--limit", "10000", "--json")
	if err != nil {
		return false, errors.New("terminal list failed")
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result *struct {
			Terminals *[]struct {
				Handle string `json:"handle"`
			} `json:"terminals"`
			TotalCount *int  `json:"totalCount"`
			Truncated  *bool `json:"truncated"`
			HostScope  *struct {
				OmittedHostIDs *[]string `json:"omittedHostIds"`
			} `json:"hostScope"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &envelope) != nil || !envelope.OK || envelope.Result == nil {
		return false, errors.New("invalid terminal list")
	}
	result := envelope.Result
	if result.Terminals == nil || result.TotalCount == nil || result.Truncated == nil || *result.Truncated || *result.TotalCount != len(*result.Terminals) || result.HostScope == nil || result.HostScope.OmittedHostIDs == nil || len(*result.HostScope.OmittedHostIDs) != 0 {
		return false, errors.New("incomplete terminal enumeration")
	}
	for _, terminal := range *result.Terminals {
		if terminal.Handle == "" {
			return false, errors.New("invalid terminal row")
		}
		if terminal.Handle == t.Terminal {
			return false, nil
		}
	}
	return true, nil
}
func (r *Runtime) NoActiveDispatch(ctx context.Context, t Ticket) (bool, error) {
	rows, err := r.dispatches(ctx, t.Run)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if !settledDispatch(row.Status) {
			return false, nil
		}
	}
	return true, nil
}

func settledDispatch(status string) bool {
	switch status {
	case "completed", "failed", "abandoned", "cancelled":
		return true
	}
	return false
}

type dispatchRow struct{ ID, Status, WorkerState string }

// dispatches enumerates every dispatch of a Run; an incomplete enumeration is an error.
func (r *Runtime) dispatches(ctx context.Context, run string) ([]dispatchRow, error) {
	if run == "" {
		return nil, errors.New("executor run unknown")
	}
	var rows []dispatchRow
	cursor := ""
	seen := map[string]bool{}
	for {
		receipt, err := r.Orca.WorkerList(ctx, orca.ListOptions{Run: run, Cursor: cursor, Limit: 100, IncludeRemote: true})
		if err != nil {
			return nil, errors.New("dispatch read failed")
		}
		var scope struct {
			Run string `json:"run"`
		}
		var page struct {
			HasMore    *bool  `json:"hasMore"`
			NextCursor string `json:"nextCursor"`
		}
		var workers []struct {
			ID          string `json:"dispatchId"`
			Status      string `json:"dispatchStatus"`
			WorkerState string `json:"workerState"`
		}
		if json.Unmarshal(receipt["scope"], &scope) != nil || scope.Run != run || json.Unmarshal(receipt["page"], &page) != nil || page.HasMore == nil || json.Unmarshal(receipt["workers"], &workers) != nil || string(receipt["workers"]) == "null" {
			return nil, errors.New("incomplete dispatch enumeration")
		}
		for _, worker := range workers {
			rows = append(rows, dispatchRow{ID: worker.ID, Status: worker.Status, WorkerState: worker.WorkerState})
		}
		if !*page.HasMore {
			return rows, nil
		}
		if page.NextCursor == "" || seen[page.NextCursor] {
			return nil, errors.New("invalid dispatch cursor")
		}
		cursor = page.NextCursor
		seen[cursor] = true
	}
}

// InspectLegacy checks remote evidence. Lookup failures never become "no PR"
// or "no complete branch" and therefore never release an uncertain ticket.
func (r *Runtime) InspectLegacy(ctx context.Context, t Ticket) (Legacy, error) {
	if !identifier.MatchString(t.Identifier) {
		return Legacy{}, errors.New("invalid ticket identifier")
	}
	repo := r.Repositories[t.Repo].Env["AGENT_GH_REPO"]
	if repo == "" {
		return Legacy{}, errors.New("missing GitHub repository")
	}
	raw, err := r.command(ctx, t.Repo, "gh", "pr", "list", "--repo", repo, "--state", "open", "--limit", "1000", "--json", "headRefName")
	if err != nil {
		return Legacy{}, errors.New("legacy PR lookup failed")
	}
	var prs []struct {
		Head string `json:"headRefName"`
	}
	if json.Unmarshal(raw, &prs) != nil || strings.TrimSpace(string(raw)) == "null" || len(prs) >= 1000 {
		return Legacy{}, errors.New("incomplete legacy PR list")
	}
	prefix := "agent/" + t.Identifier + "/"
	for _, pr := range prs {
		if strings.HasPrefix(pr.Head, prefix) {
			return Legacy{HasPR: true}, nil
		}
	}
	raw, err = r.command(ctx, t.Repo, "git", "ls-remote", "--heads", "origin", "refs/heads/"+prefix+"*")
	if err != nil {
		return Legacy{}, errors.New("legacy branch lookup failed")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.HasPrefix(fields[1], "refs/heads/"+prefix) || !commitID(fields[0]) {
			return Legacy{}, errors.New("invalid legacy branch response")
		}
		sha := fields[0]
		if _, err = r.command(ctx, t.Repo, "git", "fetch", "--no-tags", "origin", sha); err != nil {
			return Legacy{}, errors.New("legacy branch fetch failed")
		}
		raw, err = r.command(ctx, t.Repo, "git", "show", "-s", "--format=%(trailers:key=agent-status,valueonly)", sha)
		if err != nil {
			return Legacy{}, errors.New("legacy commit lookup failed")
		}
		if strings.TrimSpace(string(raw)) == "complete" {
			return Legacy{Complete: true}, nil
		}
	}
	return Legacy{}, nil
}
func commitID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
