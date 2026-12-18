package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// AnthropicVersion is the anthropic-version header of the Messages API.
const AnthropicVersion = "2026-10-21"

// anthropicMaxTokens is max_tokens when the client sends none; the Messages API requires it.
const anthropicMaxTokens = 16000

// ErrRefused is a 200 response with stop_reason "refusal": the model declined the request.
var ErrRefused = errors.New(`the model refused the request (stop_reason "refusal")`)

// AnthropicBody translates an OpenAI chat completions body to an Anthropic Messages body for one
// target: system and developer messages go to "system", user and assistant messages stay in order,
// max_tokens and stop are mapped, and all other client keys are dropped (temperature, top_p and
// top_k make the API answer 400). params is then merged over it like ChatBody does. A client body
// that the API cannot take gives a *RequestError.
func AnthropicBody(client map[string]json.RawMessage, model string, params json.RawMessage) ([]byte, error) {
	var in []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(client["messages"], &in); err != nil {
		return nil, &RequestError{"messages must be an array of messages"}
	}
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	messages := []message{}
	var system []string
	for i, m := range in {
		text, err := chatText(m.Content)
		if err != nil {
			return nil, &RequestError{fmt.Sprintf("messages[%d].content: %v", i, err)}
		}
		switch m.Role {
		case "system", "developer":
			system = append(system, text)
		case "user", "assistant":
			messages = append(messages, message{m.Role, text})
		default:
			return nil, &RequestError{fmt.Sprintf("messages[%d].role %q: an anthropic target takes only system, developer, user and assistant messages", i, m.Role)}
		}
	}

	body := map[string]json.RawMessage{}
	body["messages"], _ = json.Marshal(messages)
	if len(system) > 0 {
		body["system"], _ = json.Marshal(strings.Join(system, "\n\n"))
	}
	maxTokens := anthropicMaxTokens
	for _, k := range []string{"max_completion_tokens", "max_tokens"} {
		if v := client[k]; len(v) > 0 && string(v) != "null" {
			if err := json.Unmarshal(v, &maxTokens); err != nil || maxTokens < 1 {
				return nil, &RequestError{k + " must be a positive integer"}
			}
			break
		}
	}
	body["max_tokens"], _ = json.Marshal(maxTokens)
	if v := client["stop"]; len(v) > 0 && string(v) != "null" {
		var stops []string
		var one string
		if json.Unmarshal(v, &one) == nil {
			stops = []string{one}
		} else if json.Unmarshal(v, &stops) != nil {
			return nil, &RequestError{"stop must be a string or an array of strings"}
		}
		if len(stops) > 0 {
			body["stop_sequences"], _ = json.Marshal(stops)
		}
	}
	return withParams(body, model, params)
}

// chatText returns the text of an OpenAI message content: a string, or an array of text parts
// joined with blank lines.
func chatText(content json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parts) != nil {
		return "", errors.New("must be a string or an array of text parts")
	}
	texts := make([]string, len(parts))
	for i, p := range parts {
		if p.Type != "text" {
			return "", fmt.Errorf("part type %q is not supported by an anthropic target, only text", p.Type)
		}
		texts[i] = p.Text
	}
	return strings.Join(texts, "\n\n"), nil
}

// NewAnthropicRequest builds a request to the Anthropic API at url: a POST with body, or a GET
// when body is nil.
func NewAnthropicRequest(ctx context.Context, url, apiKey, userAgent string, body []byte) (*http.Request, error) {
	method, rd := http.MethodGet, io.Reader(nil)
	if body != nil {
		method, rd = http.MethodPost, bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Anthropic-Version", AnthropicVersion)
	return req, nil
}

// chatCompletion is the OpenAI chat.completion body that ChatFromAnthropic writes.
type chatCompletion struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

type chatChoice struct {
	Index   int `json:"index"`
	Message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"message"`
	FinishReason string `json:"finish_reason"`
}

// ChatFromAnthropic translates a successful Anthropic Messages response to an OpenAI
// chat.completion body. A refusal gives ErrRefused.
func ChatFromAnthropic(body []byte, now time.Time) ([]byte, error) {
	var r struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens         int `json:"input_tokens"`
			OutputTokens        int `json:"output_tokens"`
			CacheCreationTokens int `json:"cache_creation_input_tokens"`
			CacheReadTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("upstream returned invalid JSON: %w", err)
	}
	if r.Type != "message" {
		return nil, fmt.Errorf("upstream returned type %q, not a message", r.Type)
	}
	if r.StopReason == "refusal" {
		return nil, ErrRefused
	}
	var text strings.Builder
	for _, c := range r.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	// An answer with no text (max_tokens spent on thinking) would make a cleanup client replace
	// the transcript with nothing, so it is an error and the next account or step gets the request.
	if strings.TrimSpace(text.String()) == "" {
		return nil, fmt.Errorf("upstream returned no text (stop_reason %q)", r.StopReason)
	}
	choice := chatChoice{FinishReason: "stop"}
	choice.Message.Role, choice.Message.Content = "assistant", text.String()
	if r.StopReason == "max_tokens" {
		choice.FinishReason = "length"
	}
	out := chatCompletion{ID: r.ID, Object: "chat.completion", Created: now.Unix(), Model: r.Model, Choices: []chatChoice{choice}}
	// input_tokens leaves out the cached tokens; OpenAI counts them in prompt_tokens.
	out.Usage.PromptTokens = r.Usage.InputTokens + r.Usage.CacheCreationTokens + r.Usage.CacheReadTokens
	out.Usage.CompletionTokens = r.Usage.OutputTokens
	out.Usage.TotalTokens = out.Usage.PromptTokens + out.Usage.CompletionTokens
	return json.Marshal(out)
}
