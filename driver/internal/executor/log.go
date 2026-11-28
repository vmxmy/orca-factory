package executor

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/logx"
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/modelhealth"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
)

// Each invocation owns its logger; logging never changes durable state or IDs.
func (e *Executor) withLog(ctx context.Context) *Executor {
	local := *e
	local.logContext = e.logger()
	if logger, ok := runx.LookupLogger(ctx); ok {
		local.logContext = logger
	}
	return &local
}

func (e *Executor) logger() *slog.Logger {
	if e.logContext != nil {
		return e.logContext
	}
	w := e.Stderr
	if w == nil {
		w = os.Stderr
	}
	return logx.New("executor", w)
}

func (e *Executor) step(state machine.State, ev machine.Event) (machine.State, []machine.Effect, error) {
	next, effects, err := machine.Step(state, ev, machine.DefaultLimits)
	// This is the machine decision; its effects may still fail before application.
	e.logger().Info("transition", "from", state.Phase, "to", next.Phase, "event", ev, "effects", append([]machine.Effect{}, effects...))
	return next, effects, err
}

func (e *Executor) logError(phase machine.Phase, err error) {
	if err != nil {
		e.logger().Error("executor failed", "phase", phase, "error", logErrorSummary(err))
	}
}

// Never use external error text, including wrapped causes, as log attributes.
func logErrorSummary(err error) string {
	if errors.Is(err, context.Canceled) {
		return "context canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context deadline exceeded"
	}
	return "executor operation failed"
}

func (e *Executor) external(step string) func(error, ...any) {
	start := time.Now()
	e.logger().Info("external.start", "step", step)
	return func(err error, attrs ...any) {
		result := "ok"
		if err != nil {
			result = "error"
		}
		fields := []any{"step", step, "duration_ms", float64(time.Since(start)) / float64(time.Millisecond), "result", result}
		level := slog.LevelInfo
		if err != nil {
			level = slog.LevelError
		}
		e.logger().Log(context.Background(), level, "external.end", append(fields, attrs...)...)
	}
}

func (e *Executor) workerStart(ctx context.Context, request string, opts orca.StartOptions) (orca.Receipt, error) {
	done := e.external("worker-start")
	receipt, err := e.Orca.WorkerStart(ctx, request, opts)
	validationErr := err
	task := receiptID(receipt, "task")
	if task == "" {
		task = opts.Task
	}
	if err == nil && (task == "" || receiptID(receipt, "dispatch") == "") {
		validationErr = errors.New("worker receipt missing task or dispatch")
	}
	done(validationErr)
	return receipt, err
}

// tierModel returns configured unless the model registry marks it unavailable;
// then it returns the first available AGENT_TIER_<TIER>_FALLBACK candidate of
// the named tier and logs the switch. A candidate without a model starts with
// the agent's default model and no effort, like a configured tier.
func (e *Executor) tierModel(tier string, configured modelhealth.Ref) modelhealth.Ref {
	now := time.Now
	if e.Now != nil {
		now = e.Now
	}
	selected, err := config.SelectConfigured(e.Config.TierSettings, "AGENT_TIER_"+strings.ToUpper(tier), e.Config.Root, configured, now())
	return e.workerModelSelection(tier, configured, selected, err)
}

func (e *Executor) firstDispatchModel(tier string, configured modelhealth.Ref) (modelhealth.Ref, string) {
	key := config.FallbackKey("AGENT_TIER_" + strings.ToUpper(tier))
	fallback, fallbackErr := config.ParseFallback(e.Config.TierSettings[key])
	registry, registryErr := modelhealth.Open(e.Config.Root)
	if err := errors.Join(fallbackErr, registryErr); err != nil {
		return e.workerModelSelection(tier, configured, configured, err), ""
	}
	candidates := append([]modelhealth.Ref{configured}, fallback...)
	now := e.Now()
	selected, ok := registry.Select(candidates, now)
	if !ok {
		return modelhealth.Ref{}, modelParkReason(registry, candidates, now)
	}
	return e.workerModelSelection(tier, configured, selected, nil), ""
}

// workerCandidates returns selected followed by the tier's later fallback
// candidates the model registry does not mark unavailable, each once.
func (e *Executor) workerCandidates(tier string, configured, selected modelhealth.Ref) []modelhealth.Ref {
	candidates := []modelhealth.Ref{selected}
	fallback, fallbackErr := config.ParseFallback(e.Config.TierSettings[config.FallbackKey("AGENT_TIER_"+strings.ToUpper(tier))])
	registry, registryErr := modelhealth.Open(e.Config.Root)
	all := append([]modelhealth.Ref{configured}, fallback...)
	at := slices.IndexFunc(all, func(ref modelhealth.Ref) bool { return ref.Agent == selected.Agent && ref.Model == selected.Model })
	if fallbackErr != nil || registryErr != nil || at < 0 {
		return candidates
	}
	now := e.Now()
	for _, ref := range all[at+1:] {
		if ref.Model == "" {
			ref.Effort = ""
		}
		if !slices.Contains(candidates, ref) && registry.Status(ref, now).State != modelhealth.Unavailable {
			candidates = append(candidates, ref)
		}
	}
	return candidates
}

func (e *Executor) workerModelSelection(tier string, configured, selected modelhealth.Ref, err error) modelhealth.Ref {
	if err != nil {
		e.logger().Warn("worker model fallback unavailable; keeping configured model", "tier", tier, "error", logErrorSummary(err))
	}
	if selected != configured {
		if selected.Model == "" {
			selected.Effort = ""
		}
		e.logger().Info("worker model falls back", "tier", tier, "configured", configured.String(), "selected", selected.String())
	}
	return selected
}

func (e *Executor) taskList(ctx context.Context, run string) ([]orca.Task, error) {
	done := e.external("task-list")
	tasks, err := e.Orca.TaskList(ctx, run)
	done(err)
	return tasks, err
}

func checkpointEvidence(cp *checkpoint) any {
	if cp == nil {
		return nil
	}
	return map[string]any{"Run": cp.Run, "Task": cp.Task, "Dispatch": cp.Dispatch, "Pending": cp.Pending, "Completed": cp.Completed}
}

func recoveryWorkerPath(cp *checkpoint) string {
	if cp.MergeCause != "" {
		return "merge-correction"
	}
	if cp.Completed {
		return "completed-worker"
	}
	return "active-worker"
}

func (e *Executor) recoveryPath(cp *checkpoint, path string) {
	e.logger().Info("recovery.path", "path", path, "checkpoint", checkpointEvidence(cp))
}

func (e *Executor) recoverySnapshot(ctx context.Context, t Ticket, cp *checkpoint) {
	comments, err := e.Issues.ListComments(ctx, t.ID)
	phase, owner := "unknown", "unknown"
	if err == nil {
		comments = append(comments[:0:0], comments...)
		sort.SliceStable(comments, func(i, j int) bool { return comments[i].CreatedAt.Before(comments[j].CreatedAt) })
		for _, c := range comments {
			// Legacy handoff comments omit explicit phase and ownership lines.
			if strings.HasPrefix(c.Body, "转人: ") {
				phase, owner = string(machine.PhaseHuman), string(machine.OwnerHuman)
			}
			if strings.HasPrefix(c.Body, "Agent处置: ") {
				phase, owner = string(machine.PhaseResolver), string(machine.OwnerResolver)
			}
			for _, line := range strings.Split(c.Body, "\n") {
				if value, ok := strings.CutPrefix(line, "阶段: "); ok && value != "" {
					phase = value
				}
				if value, ok := strings.CutPrefix(line, "归属: "); ok && value != "" {
					owner = value
				}
			}
		}
	}
	e.logger().Info("recovery.snapshot", "checkpoint", checkpointEvidence(cp), "ticket_phase", phase, "ticket_owner", owner)
}
