package explain

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// APIKeyEnv is the only place the Anthropic key is read from.
const APIKeyEnv = "ANTHROPIC_API_KEY"

// DefaultModel is used when config.explain.model is empty.
const DefaultModel = "claude-sonnet-4-5"

const defaultBaseURL = "https://api.anthropic.com"

// Completer is the LLM call surface; tests inject fakes.
type Completer interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

// Client calls Anthropic's Messages API with net/http (no SDK).
type Client struct {
	APIKey  string // from ANTHROPIC_API_KEY; never logged
	Model   string
	BaseURL string // default https://api.anthropic.com
	HTTP    *http.Client
}

// NewClient builds a Client from the environment. model may be empty (DefaultModel).
// The API key is never written into logs or error strings.
func NewClient(model string) (*Client, error) {
	key := os.Getenv(APIKeyEnv)
	if key == "" {
		return nil, fmt.Errorf("%s is not set", APIKeyEnv)
	}
	if model == "" {
		model = DefaultModel
	}
	return &Client{APIKey: key, Model: model}, nil
}

type messagesRequest struct {
	Model     string         `json:"model"`
	MaxTokens int            `json:"max_tokens"`
	System    string         `json:"system,omitempty"`
	Messages  []messageParam `json:"messages"`
}

type messageParam struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type messagesResponse struct {
	Content []contentBlock `json:"content"`
	Error   *apiError      `json:"error"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type apiError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Complete sends one user turn and returns the assistant text.
func (c *Client) Complete(ctx context.Context, system, user string) (string, error) {
	model := c.Model
	if model == "" {
		model = DefaultModel
	}
	payload := messagesRequest{
		Model:     model,
		MaxTokens: 2048,
		System:    system,
		Messages:  []messageParam{{Role: "user", Content: user}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode anthropic request: %w", err)
	}
	base := c.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build anthropic request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("User-Agent", "gitsize")
	req.Header.Set("x-api-key", c.APIKey)

	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("anthropic messages: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", fmt.Errorf("read anthropic response: %w", err)
	}
	var parsed messagesResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", fmt.Errorf("decode anthropic response: HTTP %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return "", fmt.Errorf("anthropic messages: HTTP %d: %s", resp.StatusCode, msg)
	}
	var b strings.Builder
	for _, block := range parsed.Content {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "", fmt.Errorf("anthropic messages: empty text content")
	}
	return out, nil
}
