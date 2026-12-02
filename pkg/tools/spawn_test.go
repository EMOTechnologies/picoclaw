package tools

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/backgroundwork"
	"github.com/sipeed/picoclaw/pkg/bus"
)

// mockSpawner implements SubTurnSpawner for testing.
type mockSpawner struct {
	lastConfig SubTurnConfig
	done       chan struct{}
}

func (m *mockSpawner) SpawnSubTurn(ctx context.Context, cfg SubTurnConfig) (*ToolResult, error) {
	m.lastConfig = cfg
	if m.done != nil {
		close(m.done)
	}

	// Extract task from system prompt for response
	task := cfg.SystemPrompt
	if strings.Contains(task, "Task: ") {
		parts := strings.Split(task, "Task: ")
		if len(parts) > 1 {
			task = parts[1]
		}
	}
	return &ToolResult{
		ForLLM:  "Task completed: " + task,
		ForUser: "Task completed",
	}, nil
}

func TestSpawnTool_Execute_EmptyTask(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSpawnTool(manager)

	ctx := context.Background()

	tests := []struct {
		name string
		args map[string]any
	}{
		{"empty string", map[string]any{"task": ""}},
		{"whitespace only", map[string]any{"task": "   "}},
		{"tabs and newlines", map[string]any{"task": "\t\n  "}},
		{"missing task key", map[string]any{"label": "test"}},
		{"wrong type", map[string]any{"task": 123}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tool.Execute(ctx, tt.args)
			if result == nil {
				t.Fatal("Result should not be nil")
			}
			if !result.IsError {
				t.Error("Expected error for invalid task parameter")
			}
			if !strings.Contains(result.ForLLM, "task is required") {
				t.Errorf("Error message should mention 'task is required', got: %s", result.ForLLM)
			}
		})
	}
}

func TestSpawnTool_Execute_ValidTask(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSpawnTool(manager)
	spawner := &mockSpawner{done: make(chan struct{})}
	tool.SetSpawner(spawner)

	ctx := context.Background()
	args := map[string]any{
		"task":     "Write a haiku about coding",
		"label":    "haiku-task",
		"agent_id": "research",
	}

	result := tool.Execute(ctx, args)
	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if result.IsError {
		t.Errorf("Expected success for valid task, got error: %s", result.ForLLM)
	}
	if !result.Async {
		t.Error("SpawnTool should return async result")
	}
	<-spawner.done
	if spawner.lastConfig.TargetAgentID != "research" {
		t.Errorf("TargetAgentID = %q, want research", spawner.lastConfig.TargetAgentID)
	}
	if !spawner.lastConfig.Critical {
		t.Error("SpawnTool should mark background subturns as critical")
	}
}

func TestSpawnTool_Execute_NilManager(t *testing.T) {
	tool := NewSpawnTool(nil)

	ctx := context.Background()
	args := map[string]any{"task": "test task"}

	result := tool.Execute(ctx, args)
	if !result.IsError {
		t.Error("Expected error for nil manager")
	}
	if !strings.Contains(result.ForLLM, "Subagent manager not configured") {
		t.Errorf("Error message should mention manager not configured, got: %s", result.ForLLM)
	}
}

type blockingSpawner struct {
	release chan struct{}
	result  *ToolResult
	err     error
}

func (m *blockingSpawner) SpawnSubTurn(ctx context.Context, cfg SubTurnConfig) (*ToolResult, error) {
	<-m.release
	return m.result, m.err
}

// Async spawns are fire-and-forget: they must not hold the parent's reply via
// the background-work tracker, and their usage must reach the callback.
func TestSpawnTool_Execute_AsyncDoesNotHoldReplyAndForwardsUsage(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "sub-turn error", err: errors.New("sub-turn failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tracked atomic.Int32
			ctx := backgroundwork.WithTracker(context.Background(), func() func() {
				tracked.Add(1)
				return func() {}
			})

			usage := &bus.TurnUsage{TurnID: "sub-1", InputTokens: 40, OutputTokens: 4, TotalTokens: 44, Calls: 1}
			spawner := &blockingSpawner{
				release: make(chan struct{}),
				result:  &ToolResult{ForLLM: "done", CarriedUsage: usage},
				err:     tc.err,
			}
			tool := NewSpawnTool(NewSubagentManager(&MockLLMProvider{}, "test-model", "/tmp/test"))
			tool.SetSpawner(spawner)

			delivered := make(chan *ToolResult, 1)
			result := tool.ExecuteAsync(
				ctx,
				map[string]any{"task": "background task"},
				func(_ context.Context, r *ToolResult) {
					delivered <- r
				},
			)
			if result == nil || result.IsError || !result.Async {
				t.Fatalf("Execute() = %+v, want immediate async acknowledgement", result)
			}
			if n := tracked.Load(); n != 0 {
				t.Fatalf("async spawn registered %d background tracker(s), want 0", n)
			}

			close(spawner.release)
			select {
			case r := <-delivered:
				if r.CarriedUsage != usage {
					t.Fatalf("callback CarriedUsage = %+v, want sub-turn usage", r.CarriedUsage)
				}
				if (tc.err != nil) != r.IsError {
					t.Fatalf("callback IsError = %v, want %v", r.IsError, tc.err != nil)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("callback was not called after the sub-turn finished")
			}
		})
	}
}
