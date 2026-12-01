// Package machine implements the driver ticket state machine.
package machine

import "fmt"

type Phase string

const (
	PhaseUnclaimed   Phase = "待领"
	PhaseWorker      Phase = "worker 运行中"
	PhaseBranchCheck Phase = "分支检查"
	PhaseGate        Phase = "gate"
	PhaseReview      Phase = "审查"
	PhaseCorrection  Phase = "写 correction"
	PhaseOpenPR      Phase = "开 PR"
	PhaseMergeQueue  Phase = "排队合并"
	PhaseMerged      Phase = "已合并"
	PhaseAwaitHuman  Phase = "等人批"
	PhaseHuman       Phase = "转人" // Historical durable receipts.
	PhaseResolver    Phase = "Agent处置"
)

type Owner string

const (
	OwnerNone     Owner = "无"
	OwnerExecutor Owner = "执行器"
	OwnerMerge    Owner = "合并通道"
	OwnerHuman    Owner = "人" // Historical durable receipts.
	OwnerResolver Owner = "处置Agent"
)

// BoardDone is Orca's default Done column, reused for merged tickets.
const BoardDone = "completed"

// boardColumns gives each phase its own Orca workspace board column, installed
// by `orca-factory board-columns`. The historical 转人 receipt shares 等人批.
var boardColumns = map[Phase]string{
	PhaseUnclaimed:   "driver-unclaimed",
	PhaseWorker:      "driver-worker",
	PhaseBranchCheck: "driver-branch-check",
	PhaseGate:        "driver-gate",
	PhaseReview:      "driver-review",
	PhaseCorrection:  "driver-correction",
	PhaseOpenPR:      "driver-open-pr",
	PhaseMergeQueue:  "driver-merge-queue",
	PhaseResolver:    "driver-resolver",
	PhaseAwaitHuman:  "driver-await-human",
	PhaseHuman:       "driver-await-human",
	PhaseMerged:      BoardDone,
}

// BoardColumn maps a phase to the Orca board column that shows it.
func BoardColumn(p Phase) string {
	return boardColumns[p]
}

type Dependency string

const (
	DepClaude Dependency = "Claude"
	DepCodex  Dependency = "Codex"
	DepGitHub Dependency = "GitHub"
)

type Event string

const (
	EvInfraFailure Event = "infraFailure"
	EvClaim        Event = "claim"
	EvWorkerOK     Event = "workerOk"
	EvWorkerFail   Event = "workerFail"
	EvWorkerStall  Event = "workerStall"
	EvBranchOK     Event = "branchOk"
	EvBranchNo     Event = "branchNo"
	EvGateGreen    Event = "gateGreen"
	EvGateRed      Event = "gateRed"
	EvReviewGreen  Event = "reviewGreen"
	EvReviewRed    Event = "reviewRed"
	EvReviewEmpty  Event = "reviewEmpty"
	EvSessionOK    Event = "sessionOk"
	EvOpenPR       Event = "openPr"
	EvMerge        Event = "merge"
	EvConflict     Event = "conflict"
	EvExecCrash    Event = "execCrash"
	EvReadFail     Event = "readFail"
	EvTick         Event = "tick"
	EvRequeue      Event = "requeue"

	// EvWorkerUnstarted is a stopped dispatch whose turn never started: an
	// infra fault, so it is redone through correction without charging it.
	EvWorkerUnstarted Event = "workerUnstarted"

	// EvWorkerModelUnavailable is a stopped dispatch whose screen showed its
	// model's limit or an unsupported model while another candidate of the tier
	// is available. The model, not the ticket, failed: it is redone through
	// correction without charging any budget.
	EvWorkerModelUnavailable Event = "workerModelUnavailable"

	// EvWorkerScopeBlocked is a failed report naming files verified to be outside
	// SCOPE. A worker cannot change them, so a correction would only repeat it.
	EvWorkerScopeBlocked Event = "workerScopeBlocked"

	// EvWorkerScopeExtended is a worker stopped only by files outside SCOPE that
	// auto mode then approved. The work did not fail: it is redone through
	// correction without charging a correction or escalating the tier.
	EvWorkerScopeExtended Event = "workerScopeExtended"

	// EvCorrectionStalled is the coordinator's verdict that the FAIL history
	// repeats without progress. It needs stallMinCorrections charged failures to
	// compare; an earlier verdict counts as a session without a correction.
	EvCorrectionStalled Event = "correctionStalled"

	// EvWorkerOverrun is a live worker that reached the dispatch run limit
	// without worker_done. It may still be working, so only the resolver can
	// judge it; neither budget is charged.
	EvWorkerOverrun Event = "workerOverrun"
)

const stallMinCorrections = 2

type Limits struct{ Corrections, Infra, ExecFailures int }

var DefaultLimits = Limits{Corrections: 3, Infra: 3, ExecFailures: 2}

type State struct {
	Phase         Phase
	Owner         Owner
	Attempt       int
	ExecAlive     bool
	ExecUncertain bool
	WorkerResult  bool
	ManualGlob    bool
	Corrections   int
	Infra         int
	ExecFailures  int
	HumanReason   string
	Paused        map[Dependency]bool
}

// EffectKind identifies a typed side effect emitted by Step.
type EffectKind string

const (
	EffectWriteOwnership           EffectKind = "write-ownership"
	EffectEnqueueResolver          EffectKind = "enqueue-resolver"
	EffectStartCorrectionSession   EffectKind = "start-coordinator-session-for-correction"
	EffectEscalateTier             EffectKind = "escalate-tier"
	EffectRetryAfterBackoff        EffectKind = "retry-step-after-backoff"
	EffectCreateExecutorTerminal   EffectKind = "orca-terminal-create-executor"
	EffectLabelAutoImplAndReadBack EffectKind = "label-auto-impl-then-read-back"
	EffectWorkerStart              EffectKind = "worker-start-with-request-id"
	EffectWorkerRelease            EffectKind = "worker-release"
	EffectRunReviewer              EffectKind = "run-reviewer-with-diff-on-stdin"
	EffectWorkerStartChild         EffectKind = "worker-start-child-task-reuse-worktree"
	EffectOpenPR                   EffectKind = "open-pr-rest-idempotent-by-branch"
	EffectSquashMergeReadBack      EffectKind = "squash-merge-read-back"
	EffectIssueDone                EffectKind = "issue-done"
	EffectLedgerAppend             EffectKind = "ledger-append"
	EffectWorktreeRemove           EffectKind = "worktree-rm"
)

// Effect is a typed side effect the executor or scheduler must perform after a
// transition, e.g. writing an ownership comment. Step itself never performs I/O.
type Effect struct {
	Kind         EffectKind
	Owner        Owner
	Attempt      int
	Note         string
	RetryAttempt int
	// Handoff is true on EffectEnqueueResolver when escalation requires full
	// auto-failed labeling, ledger recording, and resolver handoff.
	Handoff bool
}

func (e Effect) String() string {
	switch e.Kind {
	case EffectWriteOwnership:
		return fmt.Sprintf("write-ownership owner=%s attempt=%d note=%s", e.Owner, e.Attempt, e.Note)
	case EffectRetryAfterBackoff:
		return fmt.Sprintf("retry-step-after-backoff n=%d", e.RetryAttempt)
	default:
		return string(e.Kind)
	}
}

// MarshalText formats Effect identically to String so structured JSON logs
// preserve stable, human-readable effect tokens.
func (e Effect) MarshalText() ([]byte, error) {
	return []byte(e.String()), nil
}

// FindEffect returns the first effect with kind in fx.
func FindEffect(fx []Effect, kind EffectKind) (Effect, bool) {
	for _, f := range fx {
		if f.Kind == kind {
			return f, true
		}
	}
	return Effect{}, false
}

// HasEffect reports whether fx contains at least one effect with kind.
func HasEffect(fx []Effect, kind EffectKind) bool {
	_, ok := FindEffect(fx, kind)
	return ok
}

type Rejected struct{ Reason string }

func (r Rejected) Error() string { return "不允许：" + r.Reason }

func Initial() State {
	return State{Phase: PhaseUnclaimed, Owner: OwnerNone, Paused: map[Dependency]bool{}}
}

func (s State) frozen() bool {
	for _, p := range s.Paused {
		if p {
			return true
		}
	}
	return false
}

func copyState(s State) State {
	paused := make(map[Dependency]bool, len(s.Paused))
	for k, v := range s.Paused {
		paused[k] = v
	}
	s.Paused = paused
	return s
}

func Step(in State, ev Event, lim Limits) (State, []Effect, error) {
	s := copyState(in)
	var fx []Effect
	reject := func(reason string) (State, []Effect, error) { return in, nil, Rejected{reason} }
	own := func(o Owner, note string) {
		s.Owner = o
		fx = append(fx, Effect{Kind: EffectWriteOwnership, Owner: o, Attempt: s.Attempt, Note: note})
	}
	toResolver := func(reason string, handoff bool) {
		s.Phase, s.HumanReason, s.ExecAlive = PhaseResolver, reason, false
		own(OwnerResolver, reason)
		fx = append(fx, Effect{Kind: EffectEnqueueResolver, Handoff: handoff})
	}
	correction := func(cause string) {
		s.Corrections++
		if s.Corrections > lim.Corrections {
			toResolver("correction exhausted: "+cause, true)
			return
		}
		s.Phase = PhaseCorrection
		fx = append(fx, Effect{Kind: EffectStartCorrectionSession}, Effect{Kind: EffectEscalateTier})
	}
	infra := func(what string) {
		s.Infra++
		if s.Infra >= lim.Infra {
			toResolver("infra budget exhausted: "+what, true)
			return
		}
		fx = append(fx, Effect{Kind: EffectRetryAfterBackoff, RetryAttempt: s.Infra})
	}
	startExecutor := func(note string) {
		s.Attempt++
		s.ExecAlive = true
		fx = append(fx, Effect{Kind: EffectCreateExecutorTerminal})
		own(OwnerExecutor, note)
	}

	switch ev {
	case EvInfraFailure:
		switch s.Phase {
		case PhaseUnclaimed, PhaseWorker, PhaseBranchCheck, PhaseGate, PhaseReview, PhaseCorrection, PhaseOpenPR:
		default:
			return reject("不在执行器业务阶段")
		}
		if s.frozen() {
			return reject("依赖暂停中")
		}
		infra(string(s.Phase))
	case EvClaim:
		switch {
		case s.Phase != PhaseUnclaimed:
			return reject("票不在待领状态")
		case s.Paused[DepCodex]:
			return reject("Codex 暂停中")
		}
		fx = append(fx, Effect{Kind: EffectLabelAutoImplAndReadBack})
		startExecutor("claim")
		s.Phase, s.WorkerResult = PhaseWorker, false
		fx = append(fx, Effect{Kind: EffectWorkerStart})
	case EvWorkerOK:
		if s.Phase != PhaseWorker || s.WorkerResult {
			return reject("worker 不在运行或已回报")
		}
		s.WorkerResult = true
		if s.ExecAlive {
			s.Phase = PhaseBranchCheck
			fx = append(fx, Effect{Kind: EffectWorkerRelease})
		}
	case EvWorkerFail:
		if s.Phase != PhaseWorker || !s.ExecAlive {
			return reject("没有在运行且有人接收的 worker")
		}
		correction("worker failed")
	case EvWorkerScopeBlocked:
		if s.Phase != PhaseWorker || !s.ExecAlive {
			return reject("没有在运行且有人接收的 worker")
		}
		toResolver("worker reported files outside SCOPE", true)
	case EvWorkerUnstarted:
		if s.Phase != PhaseWorker || !s.ExecAlive {
			return reject("没有在运行且有人接收的 worker")
		}
		infra("worker turn did not start")
		if s.Phase == PhaseWorker {
			s.Phase = PhaseCorrection
			fx = append(fx, Effect{Kind: EffectStartCorrectionSession})
		}
	case EvWorkerModelUnavailable, EvWorkerScopeExtended:
		if s.Phase != PhaseWorker || !s.ExecAlive {
			return reject("没有在运行且有人接收的 worker")
		}
		s.Phase = PhaseCorrection
		fx = append(fx, Effect{Kind: EffectStartCorrectionSession})
	case EvWorkerStall:
		if s.Phase != PhaseWorker || !s.ExecAlive {
			return reject("没有在运行的 worker")
		}
		if !s.frozen() {
			infra("worker stalled")
		}
	case EvWorkerOverrun:
		if s.Phase != PhaseWorker || !s.ExecAlive {
			return reject("没有在运行的 worker")
		}
		if !s.frozen() {
			toResolver("worker overran: no worker_done within run limit", true)
		}
	case EvBranchOK, EvBranchNo:
		if s.Phase != PhaseBranchCheck {
			return reject("不在分支检查")
		}
		if ev == EvBranchNo {
			toResolver("worker reported success but branch did not advance", false)
		} else {
			s.Phase = PhaseGate
		}
	case EvGateGreen, EvGateRed:
		if s.Phase != PhaseGate {
			return reject("不在 gate")
		}
		if ev == EvGateRed {
			correction("gate red")
		} else {
			s.Phase = PhaseReview
			fx = append(fx, Effect{Kind: EffectRunReviewer})
		}
	case EvReviewGreen, EvReviewRed, EvReviewEmpty:
		if s.Phase != PhaseReview {
			return reject("不在审查")
		}
		if s.Paused[DepClaude] {
			return reject("Claude 暂停中，审查员等待，不降级")
		}
		switch ev {
		case EvReviewGreen:
			s.Phase = PhaseOpenPR
		case EvReviewRed:
			correction("reviewer red")
		default:
			infra("reviewer empty output")
		}
	case EvSessionOK, EvCorrectionStalled:
		if s.Phase != PhaseCorrection {
			return reject("不在写 correction")
		}
		if s.Paused[DepClaude] {
			return reject("Claude 暂停中")
		}
		if ev == EvCorrectionStalled && s.Corrections >= stallMinCorrections {
			toResolver("correction stalled: no progress across failures", true)
			break
		}
		if ev != EvSessionOK {
			infra("coordinator session produced no correction.md")
			break
		}
		if s.Paused[DepCodex] {
			return reject("Codex 暂停中")
		}
		s.Phase, s.WorkerResult = PhaseWorker, false
		fx = append(fx, Effect{Kind: EffectWorkerStartChild})
	case EvOpenPR:
		if s.Phase != PhaseOpenPR {
			return reject("不在开 PR")
		}
		if s.Paused[DepGitHub] {
			return reject("GitHub 暂停中")
		}
		fx = append(fx, Effect{Kind: EffectOpenPR})
		s.ExecAlive = false
		if s.ManualGlob {
			toResolver("approval required by repository policy", false)
		} else {
			s.Phase = PhaseMergeQueue
			own(OwnerMerge, "handoff")
		}
	case EvMerge:
		if s.Phase != PhaseMergeQueue {
			return reject("不在合并通道")
		}
		if s.Paused[DepGitHub] {
			return reject("GitHub 暂停中")
		}
		s.Phase, s.Owner = PhaseMerged, OwnerNone
		fx = append(fx,
			Effect{Kind: EffectSquashMergeReadBack},
			Effect{Kind: EffectIssueDone},
			Effect{Kind: EffectLedgerAppend},
			Effect{Kind: EffectWorktreeRemove},
		)
	case EvConflict:
		if s.Phase != PhaseMergeQueue {
			return reject("不在合并通道")
		}
		startExecutor("merge conflict")
		correction("conflict with main")
	case EvExecCrash:
		if s.Owner != OwnerExecutor || !s.ExecAlive {
			return reject("当前没有活着的执行器")
		}
		s.ExecAlive = false
	case EvReadFail:
		if s.Owner != OwnerExecutor {
			return reject("当前归属不是执行器")
		}
		s.ExecUncertain = true
	case EvTick:
		if s.Owner != OwnerExecutor || s.ExecAlive {
			break
		}
		if s.ExecUncertain {
			s.ExecUncertain = false
			break
		}
		s.ExecFailures++
		if s.ExecFailures >= lim.ExecFailures {
			toResolver("executor failed twice", true)
			break
		}
		startExecutor("resume")
		if s.WorkerResult {
			s.Phase = PhaseBranchCheck
		}
	case EvRequeue:
		if s.Owner != OwnerHuman {
			return reject("只有归属是人的票才能放回")
		}
		s.Phase, s.Owner, s.HumanReason = PhaseUnclaimed, OwnerNone, ""
		s.Infra, s.ExecFailures, s.Corrections, s.WorkerResult = 0, 0, 0, false
	default:
		return reject("未知事件 " + string(ev))
	}
	return s, fx, nil
}
