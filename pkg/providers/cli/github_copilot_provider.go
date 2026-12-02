package cliprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	copilot "github.com/github/copilot-sdk/go"
)

type GitHubCopilotProvider struct {
	uri         string
	connectMode string // "stdio" or "grpc"

	client  *copilot.Client
	session *copilot.Session

	mu sync.Mutex
	// chatMu serializes Chat calls. The provider has one Copilot session, which
	// is a single conversation: the runtime handles one message at a time, and
	// SendAndWait cannot tell which session.idle / assistant.message belongs to
	// which caller. Overlapping calls would mix up both replies and usage.
	chatMu sync.Mutex
}

func NewGitHubCopilotProvider(uri string, connectMode string, model string) (*GitHubCopilotProvider, error) {
	if connectMode == "" {
		connectMode = "grpc"
	}

	switch connectMode {
	case "stdio":
		// TODO: Implement stdio mode for GitHub Copilot provider
		// See https://github.com/github/copilot-sdk/blob/main/docs/getting-started.md for details
		return nil, fmt.Errorf("stdio mode not implemented for GitHub Copilot provider; please use 'grpc' mode instead")
	case "grpc":
		client := copilot.NewClient(&copilot.ClientOptions{
			CLIUrl: uri,
		})
		if err := client.Start(context.Background()); err != nil {
			return nil, fmt.Errorf(
				"can't connect to Github Copilot: %w; `https://github.com/github/copilot-sdk/blob/main/docs/getting-started.md#connecting-to-an-external-cli-server` for details",
				err,
			)
		}

		session, err := client.CreateSession(context.Background(), &copilot.SessionConfig{
			Model:               model,
			OnPermissionRequest: copilot.PermissionHandler.ApproveAll,
			Hooks:               &copilot.SessionHooks{},
		})
		if err != nil {
			client.Stop()
			return nil, fmt.Errorf("create session failed: %w", err)
		}

		return &GitHubCopilotProvider{
			uri:         uri,
			connectMode: connectMode,
			client:      client,
			session:     session,
		}, nil
	default:
		return nil, fmt.Errorf("unknown connect mode: %s", connectMode)
	}
}

func (p *GitHubCopilotProvider) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.client.Stop()
		p.client = nil
		p.session = nil
	}
}

func (p *GitHubCopilotProvider) Chat(
	ctx context.Context,
	messages []Message,
	tools []ToolDefinition,
	model string,
	options map[string]any,
) (*LLMResponse, error) {
	type tempMessage struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	out := make([]tempMessage, 0, len(messages))
	for _, msg := range messages {
		out = append(out, tempMessage{
			Role:    msg.Role,
			Content: msg.Content,
		})
	}

	fullcontent, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("marshal messages: %w", err)
	}
	p.mu.Lock()
	session := p.session
	p.mu.Unlock()

	if session == nil {
		return nil, fmt.Errorf("provider closed")
	}

	p.chatMu.Lock()
	defer p.chatMu.Unlock()

	// The runtime emits assistant.usage for each model call before the turn's
	// session.idle, and the SDK runs handlers serially in arrival order. So by
	// the time SendAndWait sees session.idle, this collector has seen every
	// usage event of the turn, and unsubscribing afterwards loses nothing.
	usage := &copilotUsageCollector{}
	unsubscribe := session.On(usage.handle)
	resp, err := session.SendAndWait(ctx, copilot.MessageOptions{
		Prompt: string(fullcontent),
	})
	unsubscribe()
	if err != nil {
		return nil, fmt.Errorf("failed to send message to copilot: %w", err)
	}

	if resp == nil {
		return nil, fmt.Errorf("empty response from copilot")
	}
	if resp.Data.Content == nil {
		return nil, fmt.Errorf("no content in copilot response")
	}
	content := *resp.Data.Content

	return &LLMResponse{
		FinishReason: "stop",
		Content:      content,
		Usage:        usage.info(),
	}, nil
}

type copilotUsageCollector struct {
	mu     sync.Mutex
	input  int
	output int
	seen   bool
}

func (c *copilotUsageCollector) handle(event copilot.SessionEvent) {
	if event.Type != copilot.SessionEventTypeAssistantUsage {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = true
	if event.Data.InputTokens != nil {
		c.input += int(*event.Data.InputTokens)
	}
	if event.Data.OutputTokens != nil {
		c.output += int(*event.Data.OutputTokens)
	}
}

func (c *copilotUsageCollector) info() *UsageInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.seen {
		return nil
	}
	return &UsageInfo{
		PromptTokens:     c.input,
		CompletionTokens: c.output,
		TotalTokens:      c.input + c.output,
	}
}

func (p *GitHubCopilotProvider) GetDefaultModel() string {
	return "gpt-4.1"
}
