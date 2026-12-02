// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sipeed/picoclaw/pkg/backgroundwork"
	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// backgroundUsageWaitTimeout caps how long a Pico reply waits for tracked
// background work (summarization / condensed compaction) so its usage lands in
// the same report. It matches the legacy summarizer's own 120s call timeout.
const backgroundUsageWaitTimeout = 2 * time.Minute

// unknownModelKey is the ByModel key for calls whose model name is unknown.
const unknownModelKey = "unknown"

// turnUsage accumulates the LLM usage of one turn. Sync sub-turns share their
// parent's accumulator. Async sub-turns get their own, which is carried into
// the follow-up turn that delivers their result (see bus.InboundMessage.CarriedUsage).
type turnUsage struct {
	mu        sync.Mutex
	id        string
	calls     int
	unmetered int
	input     int
	output    int
	total     int
	model     string
	byModel   map[string]bus.ModelUsage
	pending   int
	idle      chan struct{}
}

type turnUsageKeyType struct{}

var turnUsageKey = turnUsageKeyType{}

func newTurnUsage() *turnUsage {
	return &turnUsage{id: uuid.NewString()}
}

func withTurnUsage(ctx context.Context) context.Context {
	if turnUsageFromContext(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, turnUsageKey, newTurnUsage())
}

// withTurnUsageForMessage starts the usage accumulator for the turn that
// processes msg, seeded with any usage the message carries in.
func withTurnUsageForMessage(ctx context.Context, msg bus.InboundMessage) context.Context {
	ctx = withTurnUsage(ctx)
	turnUsageFromContext(ctx).merge(msg.CarriedUsage)
	return ctx
}

func contextWithTurnUsage(ctx context.Context, u *turnUsage) context.Context {
	if u == nil {
		return ctx
	}
	return context.WithValue(ctx, turnUsageKey, u)
}

func turnUsageFromContext(ctx context.Context) *turnUsage {
	if ctx == nil {
		return nil
	}
	u, _ := ctx.Value(turnUsageKey).(*turnUsage)
	return u
}

func usageFromContext(ctx context.Context) *turnUsage {
	if ts := turnStateFromContext(ctx); ts != nil && ts.usage != nil {
		return ts.usage
	}
	return turnUsageFromContext(ctx)
}

// withBackgroundTracking lets short background work started from ctx
// (summarization, condensed compaction) hold the Pico reply until it finishes,
// so its usage is part of the same report. Async sub-turns are deliberately not
// tracked: they are fire-and-forget and carry their usage forward instead.
func withBackgroundTracking(ctx context.Context) context.Context {
	if u := usageFromContext(ctx); u != nil {
		return backgroundwork.WithTracker(ctx, u.begin)
	}
	return ctx
}

func (u *turnUsage) begin() func() {
	if u == nil {
		return func() {}
	}
	u.mu.Lock()
	u.pending++
	if u.idle == nil {
		u.idle = make(chan struct{})
	}
	u.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.pending--
			if u.pending == 0 && u.idle != nil {
				close(u.idle)
				u.idle = nil
			}
		})
	}
}

func waitForBackgroundUsage(u *turnUsage, channel string) {
	if u == nil || channel != "pico" {
		return
	}
	if !u.wait(backgroundUsageWaitTimeout) {
		logger.WarnCF("agent", "Timed out waiting for background LLM usage", map[string]any{
			"channel": channel,
			"timeout": backgroundUsageWaitTimeout.String(),
		})
	}
}

func (u *turnUsage) wait(timeout time.Duration) bool {
	if u == nil {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		u.mu.Lock()
		idle := u.idle
		u.mu.Unlock()
		if idle == nil {
			return true
		}
		select {
		case <-idle:
		case <-timer.C:
			return false
		}
	}
}

// add records one LLM call. A nil usage still counts as an (unmetered) call so
// the report is flagged incomplete instead of silently undercounting.
func (u *turnUsage) add(usage *providers.UsageInfo, model string) {
	if u == nil {
		return
	}
	if usage == nil {
		u.addUnmetered(model)
		return
	}
	total := usage.TotalTokens
	if total == 0 {
		total = usage.PromptTokens + usage.CompletionTokens
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	u.input += usage.PromptTokens
	u.output += usage.CompletionTokens
	u.total += total
	if model != "" {
		u.model = model
	}
	u.addToModelLocked(model, bus.ModelUsage{
		Calls:        1,
		InputTokens:  usage.PromptTokens,
		OutputTokens: usage.CompletionTokens,
		TotalTokens:  total,
	})
}

// addUnmetered records an LLM call whose token usage is unknown.
func (u *turnUsage) addUnmetered(model string) {
	if u == nil {
		return
	}
	logger.WarnCF("agent", "LLM call has no token usage; turn usage will be incomplete", map[string]any{
		"model": model,
	})
	u.mu.Lock()
	defer u.mu.Unlock()
	u.unmetered++
	if model != "" {
		u.model = model
	}
}

// merge folds an already-aggregated usage (e.g. carried in from an async
// sub-turn) into this turn.
func (u *turnUsage) merge(other *bus.TurnUsage) {
	if u == nil || other == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls += other.Calls
	u.unmetered += other.UnmeteredCalls
	u.input += other.InputTokens
	u.output += other.OutputTokens
	u.total += other.TotalTokens
	if u.model == "" {
		u.model = other.Model
	}
	if len(other.ByModel) == 0 && other.Calls > 0 {
		u.addToModelLocked(other.Model, bus.ModelUsage{
			Calls:        other.Calls,
			InputTokens:  other.InputTokens,
			OutputTokens: other.OutputTokens,
			TotalTokens:  other.TotalTokens,
		})
		return
	}
	for model, mu := range other.ByModel {
		u.addToModelLocked(model, mu)
	}
}

func (u *turnUsage) addToModelLocked(model string, delta bus.ModelUsage) {
	if model == "" {
		model = unknownModelKey
	}
	if u.byModel == nil {
		u.byModel = make(map[string]bus.ModelUsage)
	}
	cur := u.byModel[model]
	cur.Calls += delta.Calls
	cur.InputTokens += delta.InputTokens
	cur.OutputTokens += delta.OutputTokens
	cur.TotalTokens += delta.TotalTokens
	u.byModel[model] = cur
}

// snapshot returns the usage so far, or nil if the turn made no LLM calls.
func (u *turnUsage) snapshot() *bus.TurnUsage {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.calls == 0 && u.unmetered == 0 {
		return nil
	}
	var byModel map[string]bus.ModelUsage
	if len(u.byModel) > 0 {
		byModel = make(map[string]bus.ModelUsage, len(u.byModel))
		for model, mu := range u.byModel {
			byModel[model] = mu
		}
	}
	return &bus.TurnUsage{
		TurnID:         u.id,
		InputTokens:    u.input,
		OutputTokens:   u.output,
		TotalTokens:    u.total,
		Calls:          u.calls,
		Model:          u.model,
		ByModel:        byModel,
		UnmeteredCalls: u.unmetered,
		Incomplete:     u.unmetered > 0,
	}
}
