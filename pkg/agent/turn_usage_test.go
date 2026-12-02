package agent

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/audio/asr"
	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/media"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/tools"
)

func TestTurnUsage_AddAndSnapshot(t *testing.T) {
	var nilUsage *turnUsage
	nilUsage.add(&providers.UsageInfo{PromptTokens: 1}, "m")
	if got := nilUsage.snapshot(); got != nil {
		t.Fatalf("nil snapshot = %+v, want nil", got)
	}

	u := newTurnUsage()
	if got := u.snapshot(); got != nil {
		t.Fatalf("empty snapshot = %+v, want nil", got)
	}

	u.add(&providers.UsageInfo{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110}, "model-a")
	u.add(&providers.UsageInfo{PromptTokens: 200, CompletionTokens: 20}, "model-b")
	u.add(&providers.UsageInfo{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}, "")
	u.add(&providers.UsageInfo{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11}, "model-a")

	got := u.snapshot()
	if got == nil {
		t.Fatal("snapshot = nil")
	}
	if got.TurnID == "" {
		t.Fatal("snapshot has no TurnID")
	}
	if got.InputTokens != 311 || got.OutputTokens != 32 || got.TotalTokens != 343 || got.Calls != 4 {
		t.Fatalf("totals = %+v, want input=311 output=32 total=343 calls=4", got)
	}
	if got.Model != "model-a" {
		t.Fatalf("Model = %q, want last served model-a", got.Model)
	}
	if got.Incomplete || got.UnmeteredCalls != 0 {
		t.Fatalf("snapshot = %+v, want complete", got)
	}
	wantByModel := map[string]bus.ModelUsage{
		"model-a":       {Calls: 2, InputTokens: 110, OutputTokens: 11, TotalTokens: 121},
		"model-b":       {Calls: 1, InputTokens: 200, OutputTokens: 20, TotalTokens: 220},
		unknownModelKey: {Calls: 1, InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	}
	if !reflect.DeepEqual(got.ByModel, wantByModel) {
		t.Fatalf("ByModel = %+v, want %+v", got.ByModel, wantByModel)
	}

	// The snapshot is a copy: later calls must not change it.
	u.add(&providers.UsageInfo{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10}, "model-b")
	if got.ByModel["model-b"].Calls != 1 || got.TotalTokens != 343 {
		t.Fatalf("snapshot changed after add: %+v", got)
	}
}

func TestTurnUsage_UnmeteredCallsMarkIncomplete(t *testing.T) {
	u := newTurnUsage()
	u.add(nil, "silent-model")
	got := u.snapshot()
	if got == nil {
		t.Fatal("a turn with only unmetered calls must still report usage")
	}
	if !got.Incomplete || got.UnmeteredCalls != 1 || got.Calls != 0 || got.TotalTokens != 0 {
		t.Fatalf("snapshot = %+v, want incomplete with 1 unmetered call and 0 tokens", got)
	}

	u.add(&providers.UsageInfo{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}, "metered-model")
	got = u.snapshot()
	if !got.Incomplete || got.UnmeteredCalls != 1 || got.Calls != 1 || got.TotalTokens != 12 {
		t.Fatalf("snapshot = %+v, want 1 metered + 1 unmetered call, incomplete", got)
	}
}

func TestTurnUsage_MergeCarriedUsage(t *testing.T) {
	u := newTurnUsage()
	u.add(&providers.UsageInfo{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110}, "main-model")
	u.merge(&bus.TurnUsage{
		TurnID:       "child-turn",
		InputTokens:  40,
		OutputTokens: 4,
		TotalTokens:  44,
		Calls:        2,
		Model:        "child-model",
		ByModel: map[string]bus.ModelUsage{
			"child-model": {Calls: 2, InputTokens: 40, OutputTokens: 4, TotalTokens: 44},
		},
		UnmeteredCalls: 1,
		Incomplete:     true,
	})
	u.merge(nil)

	got := u.snapshot()
	if got.TurnID == "child-turn" {
		t.Fatal("merge must keep this turn's own TurnID")
	}
	if got.InputTokens != 140 || got.OutputTokens != 14 || got.TotalTokens != 154 || got.Calls != 3 {
		t.Fatalf("totals = %+v, want input=140 output=14 total=154 calls=3", got)
	}
	if got.Model != "main-model" || !got.Incomplete || got.UnmeteredCalls != 1 {
		t.Fatalf("snapshot = %+v, want model main-model, incomplete, 1 unmetered", got)
	}
	if got.ByModel["child-model"].TotalTokens != 44 || got.ByModel["main-model"].TotalTokens != 110 {
		t.Fatalf("ByModel = %+v, want main-model and child-model entries", got.ByModel)
	}
}

func TestTurnUsage_ContextReusesExistingAccumulator(t *testing.T) {
	ctx := withTurnUsage(context.Background())
	first := turnUsageFromContext(ctx)
	if first == nil {
		t.Fatal("expected accumulator in context")
	}
	if again := turnUsageFromContext(withTurnUsage(ctx)); again != first {
		t.Fatal("withTurnUsage replaced an existing accumulator")
	}
	if turnUsageFromContext(context.Background()) != nil {
		t.Fatal("expected no accumulator in bare context")
	}
}

type usageScriptedProvider struct {
	calls int
}

func (m *usageScriptedProvider) Chat(
	ctx context.Context,
	messages []providers.Message,
	toolDefs []providers.ToolDefinition,
	model string,
	opts map[string]any,
) (*providers.LLMResponse, error) {
	m.calls++
	if m.calls == 1 {
		return &providers.LLMResponse{
			ToolCalls: []providers.ToolCall{
				{ID: "call-1", Name: "mock_custom", Arguments: map[string]any{"task": "ping"}},
			},
			Usage: &providers.UsageInfo{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
		}, nil
	}
	return &providers.LLMResponse{
		Content: "done",
		Usage:   &providers.UsageInfo{PromptTokens: 200, CompletionTokens: 20, TotalTokens: 220},
	}, nil
}

func (m *usageScriptedProvider) GetDefaultModel() string {
	return "usage-model"
}

func TestProcessMessageSync_PublishesAccumulatedTurnUsage(t *testing.T) {
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
			},
		},
	}
	msgBus := bus.NewMessageBus()
	provider := &usageScriptedProvider{}
	al := NewAgentLoop(cfg, msgBus, provider)
	al.RegisterTool(&mockCustomTool{})

	al.processMessageSync(context.Background(), testInboundMessage(bus.InboundMessage{
		Channel:  "cli",
		SenderID: "user1",
		ChatID:   "direct",
		Content:  "run tool",
	}))

	if provider.calls != 2 {
		t.Fatalf("provider calls = %d, want 2", provider.calls)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case outbound := <-msgBus.OutboundChan():
			if outbound.Content != "done" {
				continue
			}
			if outbound.TurnUsage == nil {
				t.Fatal("final outbound message has no TurnUsage")
			}
			got := *outbound.TurnUsage
			if got.InputTokens != 300 || got.OutputTokens != 30 || got.TotalTokens != 330 {
				t.Fatalf("TurnUsage = %+v, want input=300 output=30 total=330", got)
			}
			if got.Model == "" {
				t.Fatal("TurnUsage.Model is empty")
			}
			return
		case <-deadline:
			t.Fatal("final outbound message was not published")
		}
	}
}

func TestTurnUsage_WaitTracksBackgroundWork(t *testing.T) {
	u := newTurnUsage()
	if !u.wait(10 * time.Millisecond) {
		t.Fatal("wait() with no pending work should return true")
	}

	done := u.begin()
	if u.wait(10 * time.Millisecond) {
		t.Fatal("wait() should time out while work is pending")
	}
	done()
	done()
	if !u.wait(10 * time.Millisecond) {
		t.Fatal("wait() should return true after work finished")
	}

	var nilUsage *turnUsage
	nilUsage.begin()()
	if !nilUsage.wait(time.Millisecond) {
		t.Fatal("nil wait() should return true")
	}
}

func TestPublishResponseIfNeeded_PicoWaitsForBackgroundUsage(t *testing.T) {
	al, _, msgBus, _, cleanup := newTestAgentLoop(t)
	defer cleanup()

	ctx := withTurnUsage(context.Background())
	u := turnUsageFromContext(ctx)
	u.add(&providers.UsageInfo{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110}, "main-model")
	done := u.begin()
	go func() {
		time.Sleep(50 * time.Millisecond)
		u.add(&providers.UsageInfo{PromptTokens: 40, CompletionTokens: 4, TotalTokens: 44}, "summary-model")
		done()
	}()

	al.PublishResponseIfNeeded(ctx, "pico", "pico:sess-1", "", "final reply")

	select {
	case outbound := <-msgBus.OutboundChan():
		if outbound.TurnUsage == nil || outbound.TurnUsage.TotalTokens != 154 {
			t.Fatalf("TurnUsage = %+v, want total 154 including background work", outbound.TurnUsage)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("final reply was not published")
	}
}

type usageSummaryProvider struct {
	calls atomic.Int32
}

func (p *usageSummaryProvider) Chat(
	ctx context.Context,
	messages []providers.Message,
	toolDefs []providers.ToolDefinition,
	model string,
	opts map[string]any,
) (*providers.LLMResponse, error) {
	p.calls.Add(1)
	return &providers.LLMResponse{
		Content: "summary text",
		Usage:   &providers.UsageInfo{PromptTokens: 50, CompletionTokens: 5, TotalTokens: 55},
	}, nil
}

func (p *usageSummaryProvider) GetDefaultModel() string {
	return "summary-model"
}

func TestLegacyCompact_SummarizationUsageIsTrackedAndCounted(t *testing.T) {
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:                 t.TempDir(),
				ModelName:                 "test-model",
				MaxTokens:                 4096,
				MaxToolIterations:         10,
				ContextWindow:             8000,
				SummarizeMessageThreshold: 2,
				SummarizeTokenPercent:     75,
			},
		},
	}
	provider := &usageSummaryProvider{}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	defaultAgent := al.registry.GetDefaultAgent()
	defaultAgent.Sessions.SetHistory("session-1", []providers.Message{
		{Role: "user", Content: "Question one"},
		{Role: "assistant", Content: "Answer one"},
		{Role: "user", Content: "Question two"},
		{Role: "assistant", Content: "Answer two"},
		{Role: "user", Content: "Question three"},
		{Role: "assistant", Content: "Answer three"},
	})

	ctx := withTurnUsage(context.Background())
	u := turnUsageFromContext(ctx)
	lcm := &legacyContextManager{al: al}
	if err := lcm.Compact(ctx, &CompactRequest{
		SessionKey: "session-1",
		Reason:     ContextCompressReasonSummarize,
	}); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}

	if !u.wait(3 * time.Second) {
		t.Fatal("summarization was not tracked to completion")
	}
	calls := int(provider.calls.Load())
	if calls == 0 {
		t.Fatal("expected summarization LLM call")
	}
	got := u.snapshot()
	if got == nil || got.TotalTokens != 55*calls || got.InputTokens != 50*calls {
		t.Fatalf("snapshot = %+v, want %d summarization calls counted", got, calls)
	}
}

func newSubTurnUsageTestLoop(t *testing.T) (*AgentLoop, *usageSummaryProvider) {
	t.Helper()
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
			},
		},
	}
	provider := &usageSummaryProvider{}
	return NewAgentLoop(cfg, bus.NewMessageBus(), provider), provider
}

func newSubTurnUsageTestParent(turnID string) *turnState {
	return &turnState{
		ctx:            context.Background(),
		turnID:         turnID,
		pendingResults: make(chan *tools.ToolResult, 1),
		session:        &ephemeralSessionStore{},
		usage:          newTurnUsage(),
	}
}

func TestSpawnSubTurn_SyncUsageRollsIntoParent(t *testing.T) {
	al, provider := newSubTurnUsageTestLoop(t)
	parent := newSubTurnUsageTestParent("parent-usage-sync")

	result, err := spawnSubTurn(context.Background(), al, parent, SubTurnConfig{
		Model: "gpt-4o-mini",
		Tools: []tools.Tool{},
	})
	if err != nil {
		t.Fatalf("spawnSubTurn() error = %v", err)
	}

	calls := int(provider.calls.Load())
	got := parent.usage.snapshot()
	if calls == 0 || got == nil || got.TotalTokens != 55*calls {
		t.Fatalf("parent usage = %+v, want %d sub-turn calls counted", got, calls)
	}
	if result.CarriedUsage != nil {
		t.Fatalf("sync result CarriedUsage = %+v, want nil (already in parent)", result.CarriedUsage)
	}
}

func TestSpawnSubTurn_AsyncUsageIsCarriedOnResultNotParent(t *testing.T) {
	al, provider := newSubTurnUsageTestLoop(t)
	parent := newSubTurnUsageTestParent("parent-usage-async")
	parent.usage.add(&providers.UsageInfo{PromptTokens: 7, CompletionTokens: 1, TotalTokens: 8}, "parent-model")

	result, err := spawnSubTurn(context.Background(), al, parent, SubTurnConfig{
		Model: "gpt-4o-mini",
		Tools: []tools.Tool{},
		Async: true,
	})
	if err != nil {
		t.Fatalf("spawnSubTurn() error = %v", err)
	}

	if got := parent.usage.snapshot(); got.TotalTokens != 8 || got.Calls != 1 {
		t.Fatalf("parent usage = %+v, want only the parent's own call", got)
	}
	if !parent.usage.wait(10 * time.Millisecond) {
		t.Fatal("async sub-turn must not hold the parent's reply")
	}
	calls := int(provider.calls.Load())
	carried := result.CarriedUsage
	if calls == 0 || carried == nil || carried.TotalTokens != 55*calls || carried.Calls != calls {
		t.Fatalf("CarriedUsage = %+v, want %d sub-turn calls", carried, calls)
	}
	if carried.TurnID == "" || carried.TurnID == parent.usage.snapshot().TurnID {
		t.Fatalf("CarriedUsage.TurnID = %q, want the sub-turn's own id", carried.TurnID)
	}
}

func TestProcessMessageSync_FollowUpTurnIncludesCarriedUsage(t *testing.T) {
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
			},
		},
	}
	msgBus := bus.NewMessageBus()
	provider := &fixedUsageProvider{
		content: "subagent finished",
		usage:   providers.UsageInfo{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
	}
	al := NewAgentLoop(cfg, msgBus, provider)

	// This is what the async spawn callback publishes when a sub-agent finishes.
	al.processMessageSync(context.Background(), bus.InboundMessage{
		Context: bus.InboundContext{
			Channel:  "system",
			ChatID:   "telegram:chat-1",
			ChatType: "direct",
			SenderID: "async:spawn",
		},
		Content: "Task completed. Result: 42",
		CarriedUsage: &bus.TurnUsage{
			TurnID:       "subturn-1",
			InputTokens:  500,
			OutputTokens: 50,
			TotalTokens:  550,
			Calls:        2,
			Model:        "sub-model",
			ByModel: map[string]bus.ModelUsage{
				"sub-model": {Calls: 2, InputTokens: 500, OutputTokens: 50, TotalTokens: 550},
			},
		},
	})

	got := waitForOutboundTurnUsage(t, msgBus, "subagent finished")
	if got.InputTokens != 600 || got.OutputTokens != 60 || got.TotalTokens != 660 || got.Calls != 3 {
		t.Fatalf("TurnUsage = %+v, want sub-agent (550) + follow-up call (110)", got)
	}
	if got.ByModel["sub-model"].TotalTokens != 550 {
		t.Fatalf("ByModel = %+v, want sub-model entry carried in", got.ByModel)
	}
	if got.TurnID == "subturn-1" {
		t.Fatal("follow-up turn must report under its own TurnID")
	}
}

type fixedUsageProvider struct {
	content string
	usage   providers.UsageInfo
}

func (p *fixedUsageProvider) Chat(
	ctx context.Context,
	messages []providers.Message,
	toolDefs []providers.ToolDefinition,
	model string,
	opts map[string]any,
) (*providers.LLMResponse, error) {
	usage := p.usage
	return &providers.LLMResponse{Content: p.content, Usage: &usage}, nil
}

func (p *fixedUsageProvider) GetDefaultModel() string { return "usage-model" }

func waitForOutboundTurnUsage(t *testing.T, msgBus *bus.MessageBus, content string) bus.TurnUsage {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case outbound := <-msgBus.OutboundChan():
			if outbound.Content != content {
				continue
			}
			if outbound.TurnUsage == nil {
				t.Fatalf("outbound %q has no TurnUsage", content)
			}
			return *outbound.TurnUsage
		case <-deadline:
			t.Fatalf("outbound %q was not published", content)
		}
	}
}

func TestProcessMessageSync_BtwCommandReportsTurnUsage(t *testing.T) {
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
			},
		},
		ModelList: []*config.ModelConfig{{ModelName: "test-model", Model: "openai/test-model"}},
	}
	msgBus := bus.NewMessageBus()
	provider := &fixedUsageProvider{
		content: "side answer",
		usage:   providers.UsageInfo{PromptTokens: 40, CompletionTokens: 4, TotalTokens: 44},
	}
	al := NewAgentLoop(cfg, msgBus, provider)
	useTestSideQuestionProvider(al, provider)

	al.processMessageSync(context.Background(), testInboundMessage(bus.InboundMessage{
		Channel:  "cli",
		SenderID: "user1",
		ChatID:   "direct",
		Content:  "/btw what changed?",
	}))

	got := waitForOutboundTurnUsage(t, msgBus, "side answer")
	if got.InputTokens != 40 || got.OutputTokens != 4 || got.TotalTokens != 44 {
		t.Fatalf("TurnUsage = %+v, want input=40 output=4 total=44", got)
	}
}

type usageTranscriber struct{}

func (usageTranscriber) Name() string { return "usage" }

func (usageTranscriber) Transcribe(ctx context.Context, audioFilePath string) (*asr.TranscriptionResponse, error) {
	return &asr.TranscriptionResponse{
		Text:  "hello from voice",
		Usage: &providers.UsageInfo{PromptTokens: 500, CompletionTokens: 5, TotalTokens: 505},
		Model: "audio-model",
	}, nil
}

func TestProcessMessageSync_VoiceTranscriptionUsageIsCounted(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         tmpDir,
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
			},
		},
	}
	msgBus := bus.NewMessageBus()
	provider := &fixedUsageProvider{
		content: "reply",
		usage:   providers.UsageInfo{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
	}
	al := NewAgentLoop(cfg, msgBus, provider)

	store := media.NewFileMediaStore()
	audioPath := filepath.Join(tmpDir, "voice.ogg")
	if err := os.WriteFile(audioPath, []byte("fake audio"), 0o644); err != nil {
		t.Fatalf("write audio fixture: %v", err)
	}
	ref, err := store.Store(audioPath, media.MediaMeta{
		Filename:      "voice.ogg",
		ContentType:   "audio/ogg",
		CleanupPolicy: media.CleanupPolicyForgetOnly,
	}, "scope-voice")
	if err != nil {
		t.Fatalf("store audio fixture: %v", err)
	}
	al.SetMediaStore(store)
	al.SetTranscriber(usageTranscriber{})

	al.processMessageSync(context.Background(), testInboundMessage(bus.InboundMessage{
		Channel:  "cli",
		SenderID: "user1",
		ChatID:   "direct",
		Content:  "[voice]",
		Media:    []string{ref},
	}))

	got := waitForOutboundTurnUsage(t, msgBus, "reply")
	if got.InputTokens != 600 || got.OutputTokens != 15 || got.TotalTokens != 615 {
		t.Fatalf("TurnUsage = %+v, want transcription + reply: input=600 output=15 total=615", got)
	}
}
