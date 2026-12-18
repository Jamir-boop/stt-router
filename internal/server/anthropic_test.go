package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jamir-boop/stt-router/internal/config"
)

const anthropicOK = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
	"content":[{"type":"thinking","thinking":"x","signature":"s"},{"type":"text","text":"Hello, world."}],
	"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":4}}`

const anthropicRefusal = `{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5",
	"content":[],"stop_reason":"refusal","usage":{"input_tokens":12,"output_tokens":0}}`

// anthropicEnv serves the model "cleanup" from an anthropic-type group "claude" with the given
// accounts, then from the groq group of up, if up is not nil.
func anthropicEnv(t *testing.T, claude, up *chatFake, accounts ...string) *env {
	groqURL := "http://unused.invalid"
	if up != nil {
		groqURL = up.srv.URL
	}
	cfg := baseConfig(groqURL, "g")
	p := &config.Provider{Type: config.TypeAnthropic, BaseURL: claude.srv.URL}
	for _, a := range accounts {
		p.Accounts = append(p.Accounts, &config.Account{Name: a, APIKey: key(a), Enabled: true})
	}
	cfg.Providers["claude"] = p
	cfg.Models["cleanup"] = []config.Target{{Provider: "claude", Model: "claude-opus-5-5", Params: json.RawMessage(`{"output_config":{"effort":"low"}}`)}}
	if up != nil {
		cfg.Models["cleanup"] = append(cfg.Models["cleanup"], config.Target{Provider: "groq", Model: "m1"})
	}
	return newEnv(t, cfg, "127.0.0.1:8330")
}

func TestChatAnthropic(t *testing.T) {
	claude := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, anthropicOK })
	e := anthropicEnv(t, claude, nil, "a")

	status, body, h := e.chat(`{"model":"cleanup","messages":[{"role":"system","content":"Clean up."},{"role":"user","content":"um hello"}],
		"temperature":0.7,"top_p":0.9,"max_tokens":50,"stream":false}`, "")
	if status != 200 || h.Get("Content-Type") != "application/json" {
		t.Fatalf("status %d content type %q body %s", status, h.Get("Content-Type"), body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	choice := got["choices"].([]any)[0].(map[string]any)
	if got["object"] != "chat.completion" || got["model"] != "claude-opus-5-5" || got["created"] != float64(e.clock.Now().Unix()) ||
		choice["message"].(map[string]any)["content"] != "Hello, world." || choice["finish_reason"] != "stop" {
		t.Errorf("response %s", body)
	}

	c := claude.last()
	if c.Path != "/v1/messages" || c.Account != key("a") || c.Header.Get("Anthropic-Version") != "2026-10-21" ||
		c.Header.Get("User-Agent") != "stt-router/test" || c.Header.Get("Content-Type") != "application/json" || c.Header.Get("Authorization") != "" {
		t.Errorf("path %s account %s headers %v", c.Path, c.Account, c.Header)
	}
	// temperature, top_p and stream are dropped; the params are merged.
	var sent map[string]any
	if err := json.Unmarshal(c.Body, &sent); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"model": "claude-opus-5-5", "max_tokens": float64(50), "system": "Clean up.",
		"messages":      []any{map[string]any{"role": "user", "content": "um hello"}},
		"output_config": map[string]any{"effort": "low"},
	}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("upstream body %s", c.Body)
	}
}

func TestChatAnthropicFailsOver(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		header  http.Header
		body    string
		wait    time.Duration // cooldown of account a for the model
		invalid bool
	}{
		{"429", 429, http.Header{"Retry-After": {"120"}}, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, 120 * time.Second, false},
		{"529 overloaded", 529, nil, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, 5 * time.Second, false},
		{"401", 401, nil, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`, 24 * time.Hour, true},
		{"402 billing", 402, nil, `{"type":"error","error":{"type":"billing_error","message":"no credit"}}`, time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claude := newChatFake(t, func(c chatCall) (int, http.Header, string) {
				if c.Account == key("a") {
					return tc.status, tc.header, tc.body
				}
				return 200, nil, anthropicOK
			})
			e := anthropicEnv(t, claude, nil, "a", "b")
			if status, body, _ := e.chat(chatReq("cleanup"), ""); status != 200 || !strings.Contains(body, "Hello, world.") {
				t.Fatalf("status %d %s", status, body)
			}
			if got, want := fmt.Sprint(claude.accounts()), fmt.Sprint([]string{key("a"), key("b")}); got != want {
				t.Fatalf("calls %v, want %v", got, want)
			}
			if a := e.chatState("claude", "claude-opus-5-5", "a"); !a.CooldownUntil.Equal(e.clock.Now().Add(tc.wait)) || a.Invalid != tc.invalid || a.Errors != 1 {
				t.Errorf("state of a: %+v, want a cooldown of %v", a, tc.wait)
			}
		})
	}
}

func TestChatAnthropicRefusal(t *testing.T) {
	claude := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, anthropicRefusal })
	t.Run("the next target answers", func(t *testing.T) {
		up := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, chatOK })
		e := anthropicEnv(t, claude, up, "a", "b")
		calls := len(claude.accounts())
		if status, body, _ := e.chat(chatReq("cleanup"), ""); status != 200 || body != chatOK {
			t.Fatalf("status %d %s", status, body)
		}
		// The other account of the anthropic target would refuse too.
		if len(claude.accounts()) != calls+1 || len(up.accounts()) != 1 {
			t.Errorf("calls claude %d groq %d", len(claude.accounts())-calls, len(up.accounts()))
		}
	})
	t.Run("no target accepts", func(t *testing.T) {
		e := anthropicEnv(t, claude, nil, "a")
		status, body, _ := e.chat(chatReq("cleanup"), "")
		var apiErr apiError
		if json.Unmarshal([]byte(body), &apiErr) != nil || status != 400 || !strings.Contains(apiErr.Error.Message, "refused") {
			t.Fatalf("status %d %s", status, body)
		}
		// A refusal judges the request, not the account: no cooldown.
		if a := e.chatState("claude", "claude-opus-5-5", "a"); !a.CooldownUntil.IsZero() || a.Errors != 1 {
			t.Errorf("state of a: %+v", a)
		}
	})
}

func TestChatAnthropicRejectsImageParts(t *testing.T) {
	claude := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, anthropicOK })
	up := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, chatOK })
	const req = `{"model":"cleanup","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`
	// The openai target behind it takes the request.
	e := anthropicEnv(t, claude, up, "a")
	if status, body, _ := e.chat(req, ""); status != 200 || body != chatOK || len(claude.accounts()) != 0 {
		t.Fatalf("status %d %s, claude calls %d", status, body, len(claude.accounts()))
	}
	// Alone, the anthropic target refuses it with a 400 before any upstream call.
	e = anthropicEnv(t, claude, nil, "a")
	status, body, _ := e.chat(req, "")
	if status != 400 || !strings.Contains(body, `part type \"image_url\" is not supported`) || len(claude.accounts()) != 0 {
		t.Fatalf("status %d %s, claude calls %d", status, body, len(claude.accounts()))
	}
}

func TestAnthropicAccountTest(t *testing.T) {
	claude := newChatFake(t, func(c chatCall) (int, http.Header, string) {
		if c.Account == key("bad") {
			return 401, nil, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`
		}
		return 200, nil, `{"data":[{"type":"model","id":"claude-opus-5-5"}],"has_more":true}`
	})
	e := anthropicEnv(t, claude, nil, "a", "bad")
	status, out := e.api("POST", "/api/providers/claude/accounts/a/test", "")
	if status != 200 || !strings.Contains(out, `"ok":true`) || strings.Contains(out, `"error"`) {
		t.Fatalf("test: %d %s", status, out)
	}
	c := claude.last()
	if c.Path != "/v1/models" || c.Header.Get("Anthropic-Version") != "2026-10-21" || c.Account != key("a") || len(c.Body) != 0 {
		t.Errorf("request %s headers %v body %q", c.Path, c.Header, c.Body)
	}
	if status, out := e.api("POST", "/api/providers/claude/accounts/bad/test", ""); status != 200 || !strings.Contains(out, `"result":"invalid"`) {
		t.Errorf("bad key: %d %s", status, out)
	}
}

func TestTranscriptionSkipsAnthropic(t *testing.T) {
	claude := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, anthropicOK })
	up := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, groqOK })
	e := anthropicEnv(t, claude, up, "a")
	if status, body, _ := e.simple("cleanup", ""); status != 200 || len(claude.accounts()) != 0 || len(up.accounts()) != 1 {
		t.Fatalf("status %d %s, claude calls %d", status, body, len(claude.accounts()))
	}
	e = anthropicEnv(t, claude, nil, "a")
	if status, body, _ := e.simple("cleanup", ""); status != 400 || !strings.Contains(body, "only anthropic-type targets") || len(claude.accounts()) != 0 {
		t.Fatalf("status %d %s", status, body)
	}
}

// TestChatAnthropicNoText checks that an answer with no text (max_tokens spent on thinking) is not a 200.
func TestChatAnthropicNoText(t *testing.T) {
	claude := newChatFake(t, func(chatCall) (int, http.Header, string) {
		return 200, nil, `{"id":"msg_3","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"thinking","thinking":"long","signature":"s"}],"stop_reason":"max_tokens","usage":{"input_tokens":12,"output_tokens":4}}`
	})
	e := anthropicEnv(t, claude, nil, "a")
	if status, body, _ := e.chat(chatReq("cleanup"), ""); status == 200 || !strings.Contains(body, "no text") {
		t.Fatalf("status %d %s", status, body)
	}
}
