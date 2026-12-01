package scheduler

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

type terminalSnapshot struct {
	AgentIdentity string
	LastOutputAt  int64
}

var workspacePattern = regexp.MustCompile(`^([A-Z][A-Z0-9]*-[0-9]+)-(executor|resolver-([1-9][0-9]*))(?:-([0-9]+))?$`)

func parseWorkspace(path string) (Workspace, bool) {
	match := workspacePattern.FindStringSubmatch(filepath.Base(path))
	if match == nil {
		return Workspace{}, false
	}
	copyNumber, _ := strconv.Atoi(match[4])
	if match[3] == "" {
		return Workspace{Path: path, Ticket: match[1], Kind: "executor", Copy: copyNumber}, true
	}
	round, _ := strconv.Atoi(match[3])
	return Workspace{Path: path, Ticket: match[1], Kind: "resolver", Round: round, Copy: copyNumber}, true
}

// reclaimTargets selects every workspace of a closed ticket and, for any other
// ticket, the resolver rounds older than its newest round and the Orca
// duplicates of a round below that round's highest copy.
func reclaimTargets(workspaces []Workspace, closed map[string]closedTicket) []Verdict {
	newest := map[string]int{}
	newestCopy := map[resolverRound]int{}
	for _, w := range workspaces {
		if w.Kind == "resolver" {
			newest[w.Ticket] = max(newest[w.Ticket], w.Round)
			round := resolverRound{w.Ticket, w.Round}
			newestCopy[round] = max(newestCopy[round], w.Copy)
		}
	}
	var targets []Verdict
	for _, w := range workspaces {
		switch c, ok := closed[w.Ticket]; {
		case ok:
			targets = append(targets, Verdict{Workspace: w, Reason: "ticket " + c.State})
		case w.Kind == "resolver" && w.Round < newest[w.Ticket]:
			targets = append(targets, Verdict{Workspace: w, Reason: fmt.Sprintf("superseded by resolver round %d", newest[w.Ticket])})
		case w.Kind == "resolver" && w.Copy < newestCopy[resolverRound{w.Ticket, w.Round}]:
			targets = append(targets, Verdict{Workspace: w, Reason: fmt.Sprintf("superseded by duplicate of resolver round %d", w.Round)})
		}
	}
	return targets
}

// reclaimPrecheckBlocks evaluates non-git reclaim blockers from an in-memory snapshot.
func reclaimPrecheckBlocks(pinned bool, terminals []terminalSnapshot, terminalErr bool, canClose bool, now time.Time) []string {
	var blocks []string
	if pinned {
		blocks = append(blocks, "pinned")
	}
	if terminalErr {
		blocks = append(blocks, "terminal-unknown")
	}
	for _, terminal := range terminals {
		if !canClose || terminal.AgentIdentity != "" || terminal.LastOutputAt <= 0 || now.Sub(time.UnixMilli(terminal.LastOutputAt)) < reclaimTerminalIdle {
			blocks = append(blocks, "terminal-running")
			break
		}
	}
	return blocks
}

// canBackupReclaim reports whether a closed workspace's blockers are limited to
// local git state that can be safely backed up before removal.
func canBackupReclaim(canClose bool, blocks []string) bool {
	if !canClose || len(blocks) == 0 {
		return false
	}
	for _, block := range blocks {
		if block != "dirty" && block != "unpushed" {
			return false
		}
	}
	return true
}
