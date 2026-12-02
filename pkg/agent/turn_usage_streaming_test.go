package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/channels/pico"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/providers"
)

func runMeteredStreamingTurn(t *testing.T, al *AgentLoop) (*bus.TurnUsage, error) {
	t.Helper()
	ctx := withTurnUsage(context.Background())
	_, err := al.runAgentLoop(ctx, al.GetRegistry().GetDefaultAgent(), configuredStreamingProcessOptions("pico"))
	return turnUsageFromContext(ctx).snapshot(), err
}

// A stream that completed but whose chunks could not be shown is replaced by a
// Chat call. Both calls were billed, so both must be metered.
func TestConfiguredStreaming_DroppedStreamResponseIsMetered(t *testing.T) {
	cfg := newConfiguredStreamingTestConfig(t, true, true, nil)
	msgBus := bus.NewMessageBus()
	msgBus.SetStreamDelegate(configuredStreamingDelegate{
		streamer: &failingUpdateStreamer{err: errors.New("draft failed")},
	})
	provider := &configuredStreamingProvider{
		streamPlan: []configuredStreamingCall{{
			chunks: []string{"not visible"},
			response: &providers.LLMResponse{
				Content: "stream response",
				Usage:   &providers.UsageInfo{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
			},
		}},
		chatResponse: &providers.LLMResponse{
			Content: "chat fallback",
			Usage:   &providers.UsageInfo{PromptTokens: 50, CompletionTokens: 5, TotalTokens: 55},
		},
	}
	al := NewAgentLoop(cfg, msgBus, provider)

	got, err := runMeteredStreamingTurn(t, al)
	if err != nil {
		t.Fatalf("runAgentLoop() error = %v", err)
	}
	if provider.streamCalls != 1 || provider.chatCalls != 1 {
		t.Fatalf("calls = stream:%d chat:%d, want 1 each", provider.streamCalls, provider.chatCalls)
	}
	if got == nil || got.Calls != 2 || got.TotalTokens != 165 || got.Incomplete {
		t.Fatalf("usage = %+v, want both calls metered (110 + 55)", got)
	}
}

// A stream that fails after the user already saw output still cost tokens.
// The provider returned no usage, so the turn must be flagged incomplete.
func TestConfiguredStreaming_VisibleStreamFailureMarksUsageIncomplete(t *testing.T) {
	cfg := newConfiguredStreamingTestConfig(t, true, true, nil)
	msgBus := bus.NewMessageBus()
	msgBus.SetStreamDelegate(configuredStreamingDelegate{streamer: &recordingStreamer{}})
	provider := &configuredStreamingProvider{
		streamPlan: []configuredStreamingCall{{
			chunks: []string{"partial answer that the user saw"},
			err:    errors.New("connection reset mid-stream"),
		}},
	}
	al := NewAgentLoop(cfg, msgBus, provider)

	got, _ := runMeteredStreamingTurn(t, al)
	if got == nil || !got.Incomplete || got.UnmeteredCalls != 1 {
		t.Fatalf("usage = %+v, want an incomplete report with 1 unmetered call", got)
	}
}

// End to end: a streamed Pico reply must still deliver the aggregated
// turn_usage to the WebSocket client, even though the channel manager drops
// the final outbound message as a duplicate of the stream.
func TestStreamedPicoTurn_DeliversTurnUsageToClient(t *testing.T) {
	cfg := newConfiguredStreamingTestConfig(t, true, true, nil)
	cfg.Channels = config.ChannelsConfig{"pico": newConfiguredStreamingPicoChannel(t, true)}

	msgBus := bus.NewMessageBus()
	provider := &configuredStreamingProvider{
		streamPlan: []configuredStreamingCall{{
			chunks: []string{"Hello from the stream"},
			response: &providers.LLMResponse{
				Content: "Hello from the stream",
				Usage:   &providers.UsageInfo{PromptTokens: 120, CompletionTokens: 12, TotalTokens: 132},
			},
		}},
	}
	al := NewAgentLoop(cfg, msgBus, provider)

	cm, err := channels.NewManager(&config.Config{}, msgBus, nil)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	picoSettings := &config.PicoSettings{
		Streaming: config.StreamingConfig{Enabled: true, ThrottleSeconds: 1, MinGrowthChars: 40},
	}
	picoSettings.SetToken("test-token")
	picoChannel, err := pico.NewPicoChannel(cfg.Channels["pico"], picoSettings, msgBus)
	if err != nil {
		t.Fatalf("NewPicoChannel() error = %v", err)
	}
	cm.RegisterChannel("pico", picoChannel)
	al.SetChannelManager(cm)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err = cm.StartAll(ctx); err != nil {
		t.Fatalf("StartAll() error = %v", err)
	}
	defer cm.StopAll(context.Background())
	go al.Run(ctx)

	server := httptest.NewServer(picoChannel)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/pico/ws?session_id=metering-1"
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer test-token"}})
	if err != nil {
		t.Fatalf("dial pico: %v", err)
	}
	if resp != nil {
		resp.Body.Close()
	}
	defer conn.Close()

	if err := conn.WriteJSON(map[string]any{
		"type":    "message.send",
		"payload": map[string]any{"content": "hi"},
	}); err != nil {
		t.Fatalf("send: %v", err)
	}

	var streamedID string
	deadline := time.Now().Add(10 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		var frame struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if err := conn.ReadJSON(&frame); err != nil {
			t.Fatalf("no turn_usage before read error (streamed message %q): %v", streamedID, err)
		}
		if frame.Type == "message.create" && frame.Payload["content"] == "Hello from the stream" {
			streamedID, _ = frame.Payload["message_id"].(string)
		}
		usage, ok := frame.Payload["turn_usage"].(map[string]any)
		if !ok {
			continue
		}
		if streamedID == "" {
			t.Fatalf("turn_usage arrived before the streamed message: %+v", frame)
		}
		if frame.Type != "message.update" || frame.Payload["message_id"] != streamedID {
			t.Fatalf("turn_usage frame = %s %v, want message.update of streamed message %q",
				frame.Type, frame.Payload["message_id"], streamedID)
		}
		if frame.Payload["content"] != "Hello from the stream" {
			t.Fatalf("usage update changed content to %q", frame.Payload["content"])
		}
		if usage["total_tokens"] != float64(132) || usage["calls"] != float64(1) || usage["turn_id"] == "" {
			t.Fatalf("turn_usage = %+v, want 132 tokens from 1 call with a turn_id", usage)
		}
		return
	}
}
