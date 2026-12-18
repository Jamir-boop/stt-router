package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jamir-boop/stt-router/internal/config"
)

const chatOK = `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Hello, world."},"finish_reason":"stop"}],"usage":{"total_tokens":9}}`

// chatCall is one request that a chatFake saw.
type chatCall struct {
	Path    string
	Header  http.Header
	Body    []byte
	Account string // the Bearer key, or the x-api-key of an anthropic-type request
}

// model is the "model" of a JSON request body.
func (c chatCall) model() string {
	var b struct{ Model string }
	_ = json.Unmarshal(c.Body, &b)
	return b.Model
}

// chatFake is a fake upstream for chat completions. It does not parse the body, so it can also
// answer a transcription. handle returns status, headers and body per request.
type chatFake struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []chatCall
	handle func(c chatCall) (int, http.Header, string)
}

func newChatFake(t *testing.T, handle func(c chatCall) (int, http.Header, string)) *chatFake {
	f := &chatFake{handle: handle}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c := chatCall{Path: r.URL.Path, Header: r.Header.Clone(), Body: b,
			Account: cmp.Or(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.Header.Get("X-Api-Key"))}
		f.mu.Lock()
		f.calls = append(f.calls, c)
		f.mu.Unlock()
		status, h, body := f.handle(c)
		w.Header().Set("Content-Type", "application/json")
		for k, v := range h {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *chatFake) accounts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Account)
	}
	return out
}

func (f *chatFake) last() chatCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func chatReq(model string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"um hello"}]}`
}

func (e *env) chat(body, auth string) (int, string, http.Header) {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.http.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(b), resp.Header
}

// chatState returns a copy of the state of one account for one upstream chat model.
func (e *env) chatState(provider, model, name string) account {
	e.t.Helper()
	e.srv.mu.Lock()
	defer e.srv.mu.Unlock()
	a := e.srv.accounts[accountKey(chatGroup(provider, model), name)]
	if a == nil {
		e.t.Fatalf("no chat state for %s %s %s", provider, model, name)
	}
	return *a
}

// providerStatus returns what the status API reports for a provider group.
func (e *env) providerStatus(provider string) providerView {
	e.t.Helper()
	_, out := e.api("GET", "/api/status", "")
	var st struct{ Providers []providerView }
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		e.t.Fatal(err)
	}
	for _, p := range st.Providers {
		if p.Name == provider {
			return p
		}
	}
	e.t.Fatalf("no provider %s in %s", provider, out)
	return providerView{}
}

func TestChatPassThrough(t *testing.T) {
	up := newChatFake(t, func(chatCall) (int, http.Header, string) {
		return 200, http.Header{"Content-Type": {"application/json; charset=utf-8"}}, chatOK
	})
	cfg := baseConfig(up.srv.URL+"/openai/v1", "a")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "openai/gpt-oss-20b",
		Params: json.RawMessage(`{"reasoning_effort":"low","thinking":{"type":"disabled"},"temperature":null}`)}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	status, body, h := e.chat(`{"model":"cleanup","messages":[{"role":"user","content":"um, a & b <c>"}],
		"temperature":0.7,"reasoning_effort":"high","max_tokens":50,"stream":false}`, "")
	if status != 200 || body != chatOK || h.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("status %d content type %q body %s", status, h.Get("Content-Type"), body)
	}
	c := up.last()
	if c.Path != "/openai/v1/chat/completions" || c.Account != key("a") || c.Header.Get("User-Agent") != "stt-router/test" ||
		c.Header.Get("Content-Type") != "application/json" {
		t.Errorf("path %s account %s headers %v", c.Path, c.Account, c.Header)
	}
	// The model is the target's, the params replace or delete keys, and the other keys stay as sent.
	var sent map[string]any
	if err := json.Unmarshal(c.Body, &sent); err != nil {
		t.Fatalf("upstream body %s: %v", c.Body, err)
	}
	want := map[string]any{
		"model": "openai/gpt-oss-20b", "reasoning_effort": "low", "thinking": map[string]any{"type": "disabled"},
		"messages":   []any{map[string]any{"role": "user", "content": "um, a & b <c>"}},
		"max_tokens": float64(50), "stream": false,
	}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("upstream body %s", c.Body)
	}
}

func TestChatFailsOver(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		header  http.Header
		body    string
		wait    time.Duration // cooldown of account a for the model
		invalid bool
	}{
		{"429 with Retry-After", 429, http.Header{"Retry-After": {"120"}}, `{"error":{"message":"rate limited"}}`, 120 * time.Second, false},
		{"429 without Retry-After", 429, nil, `{"error":{"message":"Too many requests"}}`, 30 * time.Second, false},
		{"502", 502, nil, `bad gateway`, 5 * time.Second, false},
		{"503", 503, nil, `{"error":{"code":"bad_response_status_code","message":"upstream failed"}}`, 5 * time.Second, false},
		{"402 quota", 402, nil, `{"error":{"message":"no credit"}}`, time.Hour, false},
		{"401 invalid key", 401, nil, `{"error":{"message":"Invalid API Key"}}`, 24 * time.Hour, true},
		{"200 that is not JSON", 200, nil, `<html>maintenance</html>`, 5 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newChatFake(t, func(c chatCall) (int, http.Header, string) {
				if c.Account == key("a") {
					return tc.status, tc.header, tc.body
				}
				return 200, nil, chatOK
			})
			cfg := baseConfig(up.srv.URL, "a", "b")
			cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}}
			e := newEnv(t, cfg, "127.0.0.1:8330")
			if status, body, _ := e.chat(chatReq("cleanup"), ""); status != 200 || body != chatOK {
				t.Fatalf("status %d %s", status, body)
			}
			if got, want := fmt.Sprint(up.accounts()), fmt.Sprint([]string{key("a"), key("b")}); got != want {
				t.Fatalf("calls %v, want %v", got, want)
			}
			if a := e.chatState("groq", "m1", "a"); !a.CooldownUntil.Equal(e.clock.Now().Add(tc.wait)) || a.Invalid != tc.invalid || a.Errors != 1 {
				t.Errorf("state of a: %+v, want a cooldown of %v", a, tc.wait)
			}
			// While a cools down, the next request goes to b alone.
			if status, _, _ := e.chat(chatReq("cleanup"), ""); status != 200 || fmt.Sprint(up.accounts()[2:]) != fmt.Sprint([]string{key("b")}) {
				t.Errorf("status %d calls %v", status, up.accounts())
			}
		})
	}
}

func TestChatBackoffDoubles(t *testing.T) {
	up := newChatFake(t, func(chatCall) (int, http.Header, string) {
		return 429, nil, `{"error":{"message":"Too many requests"}}`
	})
	cfg := baseConfig(up.srv.URL, "a")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")
	for _, want := range []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second} {
		status, _, h := e.chat(chatReq("cleanup"), "")
		if status != 429 || h.Get("Retry-After") != fmt.Sprint(int(want.Seconds())) {
			t.Fatalf("status %d Retry-After %q, want %v", status, h.Get("Retry-After"), want)
		}
		e.clock.Add(want)
	}
}

func TestChatCooldownIsPerModel(t *testing.T) {
	up := newChatFake(t, func(c chatCall) (int, http.Header, string) {
		switch {
		case strings.HasSuffix(c.Path, "/audio/transcriptions"):
			return 200, nil, groqOK
		case c.model() == "m-x":
			return 429, http.Header{"Retry-After": {"300"}}, `{"error":{"message":"rate limited"}}`
		}
		return 200, nil, chatOK
	})
	cfg := baseConfig(up.srv.URL, "a")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m-x"}}
	cfg.Models["other"] = []config.Target{{Provider: "groq", Model: "m-y"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	if status, _, h := e.chat(chatReq("cleanup"), ""); status != 429 || h.Get("Retry-After") != "300" {
		t.Fatalf("status %d Retry-After %q", status, h.Get("Retry-After"))
	}
	// Account a cools down for m-x only: m-y and the transcriptions still use it.
	if status, _, _ := e.chat(chatReq("other"), ""); status != 200 {
		t.Errorf("another chat model: status %d", status)
	}
	if status, body, _ := e.simple("whisper", ""); status != 200 {
		t.Errorf("transcription: status %d %s", status, body)
	}
	calls := len(up.accounts())
	if status, _, _ := e.chat(chatReq("cleanup"), ""); status != 429 || len(up.accounts()) != calls {
		t.Errorf("m-x must stay blocked without an upstream call: status %d, calls %d, want %d", status, len(up.accounts()), calls)
	}
	e.srv.mu.Lock()
	tr := *e.srv.accounts["groq/a"]
	e.srv.mu.Unlock()
	if !tr.CooldownUntil.IsZero() || tr.Errors != 0 {
		t.Errorf("transcription state of a: %+v", tr)
	}
	if x, y := e.chatState("groq", "m-x", "a"), e.chatState("groq", "m-y", "a"); x.CooldownUntil.IsZero() || !y.CooldownUntil.IsZero() || y.Errors != 0 {
		t.Errorf("m-x %+v, m-y %+v", x, y)
	}
}

func TestChatClientErrorTriesNextTarget(t *testing.T) {
	refuse := `{"error":{"message":"unsupported parameter: reasoning_effort","type":"invalid_request_error"}}`
	setup := func(t *testing.T, secondStatus int, secondBody string) (*env, *chatFake, *chatFake) {
		groq := newChatFake(t, func(chatCall) (int, http.Header, string) { return 400, nil, refuse })
		second := newChatFake(t, func(chatCall) (int, http.Header, string) { return secondStatus, nil, secondBody })
		cfg := baseConfig(groq.srv.URL, "a", "b")
		cfg.Providers["tokenrouter"] = &config.Provider{Type: config.TypeOpenAI, BaseURL: second.srv.URL,
			Accounts: []*config.Account{{Name: "t1", APIKey: key("t1"), Enabled: true}}}
		cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}, {Provider: "tokenrouter", Model: "m2"}}
		return newEnv(t, cfg, "127.0.0.1:8330"), groq, second
	}
	t.Run("the next target answers", func(t *testing.T) {
		e, groq, second := setup(t, 200, chatOK)
		if status, body, _ := e.chat(chatReq("cleanup"), ""); status != 200 || body != chatOK {
			t.Fatalf("status %d %s", status, body)
		}
		// The other account of the first target would refuse the request too.
		if len(groq.accounts()) != 1 || len(second.accounts()) != 1 || second.last().model() != "m2" {
			t.Fatalf("calls groq %d second %d", len(groq.accounts()), len(second.accounts()))
		}
		if a := e.chatState("groq", "m1", "a"); !a.CooldownUntil.IsZero() || a.Errors != 1 {
			t.Errorf("a refusal must not cool down the account: %+v", a)
		}
	})
	t.Run("every target refuses", func(t *testing.T) {
		e, groq, second := setup(t, 422, `{"error":{"message":"bad messages","type":"invalid_request_error"}}`)
		status, body, _ := e.chat(chatReq("cleanup"), "")
		if status != 422 || !strings.Contains(body, "bad messages") || len(groq.accounts()) != 1 || len(second.accounts()) != 1 {
			t.Fatalf("status %d %s, calls groq %d second %d", status, body, len(groq.accounts()), len(second.accounts()))
		}
		if _, logs := e.api("GET", "/api/logs", ""); !strings.Contains(logs, `"status":422`) {
			t.Errorf("logs %s", logs)
		}
	})
	t.Run("a refusal wins over a target that cools down", func(t *testing.T) {
		e, _, second := setup(t, 200, chatOK)
		e.srv.mu.Lock()
		e.srv.acct(chatGroup("tokenrouter", "m2"), "t1").CooldownUntil = e.clock.Now().Add(time.Hour)
		e.srv.mu.Unlock()
		if status, body, _ := e.chat(chatReq("cleanup"), ""); status != 400 || !strings.Contains(body, "unsupported parameter") || len(second.accounts()) != 0 {
			t.Fatalf("status %d %s", status, body)
		}
	})
}

func TestChatSkipsOtherProviderTypes(t *testing.T) {
	eleven := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, elevenOK })
	up := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, chatOK })
	cfg := baseConfig(up.srv.URL, "a")
	cfg.Providers["eleven"] = &config.Provider{Type: config.TypeElevenLabs, BaseURL: eleven.srv.URL,
		Accounts: []*config.Account{{Name: "e1", APIKey: key("e1"), Enabled: true}}}
	cfg.Models["cleanup"] = []config.Target{{Provider: "eleven", Model: "scribe_v3"}, {Provider: "groq", Model: "m1"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")
	if status, body, _ := e.chat(chatReq("cleanup"), ""); status != 200 || body != chatOK || len(eleven.accounts()) != 0 {
		t.Fatalf("status %d %s, elevenlabs calls %d", status, body, len(eleven.accounts()))
	}
}

func TestChatAllAccountsCoolingDown(t *testing.T) {
	up := newChatFake(t, func(chatCall) (int, http.Header, string) {
		return 429, http.Header{"Retry-After": {"120"}}, `{"error":{"message":"rate limited"}}`
	})
	cfg := baseConfig(up.srv.URL, "a", "b")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	status, body, h := e.chat(chatReq("cleanup"), "")
	var apiErr apiError
	if json.Unmarshal([]byte(body), &apiErr) != nil || status != 429 || h.Get("Retry-After") != "120" || apiErr.Error.Type != "rate_limit_error" ||
		!strings.Contains(apiErr.Error.Message, "last error: groq/b: HTTP 429") || len(up.accounts()) != 2 {
		t.Fatalf("status %d Retry-After %q body %s, calls %d", status, h.Get("Retry-After"), body, len(up.accounts()))
	}
	// Both accounts cool down: no upstream call, and Retry-After counts down.
	e.clock.Add(20 * time.Second)
	if status, _, h := e.chat(chatReq("cleanup"), ""); status != 429 || h.Get("Retry-After") != "100" || len(up.accounts()) != 2 {
		t.Fatalf("status %d Retry-After %q, calls %d", status, h.Get("Retry-After"), len(up.accounts()))
	}
}

func TestChatRequestChecks(t *testing.T) {
	up := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, chatOK })
	cfg := baseConfig(up.srv.URL, "a")
	cfg.Providers["eleven"] = &config.Provider{Type: config.TypeElevenLabs, BaseURL: "http://unused.invalid",
		Accounts: []*config.Account{{Name: "e1", APIKey: key("e1"), Enabled: true}}}
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}}
	cfg.Models["scribe"] = []config.Target{{Provider: "eleven", Model: "scribe_v3"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	for _, tc := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"stream", `{"model":"cleanup","stream":true,"messages":[]}`, 400, "stream is not supported"},
		{"array", `[1]`, 400, "JSON object"},
		{"string", `"cleanup"`, 400, "JSON object"},
		{"null", `null`, 400, "JSON object"},
		{"cut JSON", `{"model":`, 400, "JSON object"},
		{"empty body", ``, 400, "JSON object"},
		{"no model", `{"messages":[]}`, 400, "model is required"},
		{"model is a number", `{"model":7}`, 400, "model is required"},
		{"model is null", `{"model":null}`, 400, "model is required"},
		{"unknown model", chatReq("nope"), 404, "not served"},
		{"no chat target", chatReq("scribe"), 400, "no openai-type or anthropic-type target"},
		{"body over 1 MB", `{"model":"cleanup","messages":[{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}]}`, 413, "larger than 1 MB"},
	} {
		status, body, _ := e.chat(tc.body, "")
		var apiErr apiError
		if json.Unmarshal([]byte(body), &apiErr) != nil || status != tc.status || !strings.Contains(apiErr.Error.Message, tc.want) {
			t.Errorf("%s: status %d body %s, want %d with %q", tc.name, status, body, tc.status, tc.want)
		}
	}
	if n := len(up.accounts()); n != 0 {
		t.Errorf("bad requests must not reach the upstream: %d calls", n)
	}
	if status, body, _ := e.chat(`{"model":"nope","stream":false}`, ""); status != 404 || !strings.Contains(body, `"code":"model_not_found"`) {
		t.Errorf("unknown model: status %d %s", status, body)
	}
	// An unknown name is neither echoed nor logged in full.
	status, body, _ := e.chat(`{"model":"`+strings.Repeat("n", 5000)+`"}`, "")
	var l struct{ Entries []LogEntry }
	_, logs := e.api("GET", "/api/logs", "")
	if err := json.Unmarshal([]byte(logs), &l); err != nil || status != 404 || len(body) > 400 || len(l.Entries[len(l.Entries)-1].Error) > 400 {
		t.Errorf("long unknown model: status %d, response %d bytes, log %s (err %v)", status, len(body), logs, err)
	}
}

func TestChatClientAuth(t *testing.T) {
	up := newChatFake(t, func(chatCall) (int, http.Header, string) { return 200, nil, chatOK })
	const clientKey = "sk-client-0123456789"
	newCfg := func() *config.Config {
		cfg := baseConfig(up.srv.URL, "a")
		cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}}
		return cfg
	}
	check := func(e *env, auth string, want int) {
		t.Helper()
		if status, _, _ := e.chat(chatReq("cleanup"), auth); status != want {
			t.Errorf("auth %q: status %d, want %d", auth, status, want)
		}
	}
	t.Run("no client keys on loopback", func(t *testing.T) {
		check(newEnv(t, newCfg(), "127.0.0.1:8330"), "", 200)
	})
	t.Run("client keys", func(t *testing.T) {
		cfg := newCfg()
		cfg.ClientKeys = []config.ClientKey{{Name: "laptop", Key: clientKey}}
		e := newEnv(t, cfg, "127.0.0.1:8330")
		calls := len(up.accounts())
		check(e, "", 401)
		check(e, "wrong", 401)
		if len(up.accounts()) != calls {
			t.Error("a refused request must not reach the upstream")
		}
		check(e, clientKey, 200)
		if _, logs := e.api("GET", "/api/logs", ""); !strings.Contains(logs, `"client_key":"laptop"`) {
			t.Errorf("logs %s", logs)
		}
	})
	t.Run("non-loopback without keys", func(t *testing.T) {
		check(newEnv(t, newCfg(), "0.0.0.0:8330"), "", 401)
	})
	t.Run("keyless_loopback", func(t *testing.T) {
		cfg := newCfg()
		cfg.ClientKeys = []config.ClientKey{{Name: "laptop", Key: clientKey}}
		cfg.KeylessLoopback = true
		e := newEnv(t, cfg, "0.0.0.0:8330")
		check(e, "", 200)      // the test client connects from 127.0.0.1
		check(e, "wrong", 200) // OpenWhispr sends its own key; on loopback it counts as keyless
		check(e, clientKey, 200)
	})
}

func TestChatIsLogged(t *testing.T) {
	up := newChatFake(t, func(c chatCall) (int, http.Header, string) {
		if c.model() == "m2" {
			return 200, nil, chatOK
		}
		return 503, nil, `{"error":{"code":"bad_response_status_code"}}`
	})
	cfg := baseConfig(up.srv.URL, "a")
	cfg.ClientKeys = []config.ClientKey{{Name: "laptop", Key: "sk-client-0123456789"}}
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}, {Provider: "groq", Model: "m2"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	const secret = "my private words"
	body := `{"model":"cleanup","messages":[{"role":"user","content":"` + secret + `"}]}`
	if status, _, _ := e.chat(body, "sk-client-0123456789"); status != 200 {
		t.Fatalf("status %d", status)
	}
	if status, _, _ := e.chat(`{"model":"nope"}`, "sk-client-0123456789"); status != 404 {
		t.Fatalf("status %d", status)
	}
	// A transcription entry has no kind.
	resp := e.transcribe(form{fields: [][2]string{{"model", "nope"}}, file: []byte("x")}, "sk-client-0123456789")
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("transcription status %d", resp.StatusCode)
	}

	_, logs := e.api("GET", "/api/logs", "")
	var l struct{ Entries []LogEntry }
	if err := json.Unmarshal([]byte(logs), &l); err != nil || len(l.Entries) != 3 {
		t.Fatalf("logs %s (err %v)", logs, err)
	}
	got := l.Entries[0]
	if got.Kind != "chat" || got.ClientKey != "laptop" || got.Model != "cleanup" || got.Provider != "groq" || got.Account != "a" || got.UpstreamModel != "m2" ||
		got.Attempts != 2 || got.Status != 200 || got.Error != "" || got.UploadBytes != int64(len(body)) {
		t.Errorf("chat entry %+v", got)
	}
	if got := l.Entries[1]; got.Kind != "chat" || got.Status != 404 || got.Model != "" || !strings.Contains(got.Error, `"nope"`) {
		t.Errorf("failed chat entry %+v", got)
	}
	if got := l.Entries[2]; got.Kind != "" || strings.Contains(logs, `"kind":""`) {
		t.Errorf("transcription entry %+v in %s", got, logs)
	}
	_, status := e.api("GET", "/api/status", "")
	var st struct {
		Totals     map[string]Counter
		TotalsChat map[string]Counter `json:"totals_chat"`
	}
	if err := json.Unmarshal([]byte(status), &st); err != nil || st.Totals["all"].Requests != 3 || st.Totals["all"].Success != 1 ||
		st.TotalsChat["all"].Requests != 2 || st.TotalsChat["today"].Requests != 2 || st.TotalsChat["all"].Success != 1 {
		t.Errorf("totals %s (err %v)", status, err)
	}
	// The log has no message text and no key.
	for _, text := range []string{secret, key("a"), "sk-client-0123456789"} {
		if strings.Contains(logs+status, text) {
			t.Errorf("%q found in the log or the status", text)
		}
	}
}

func TestChatClientAbort(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	up := newChatFake(t, func(chatCall) (int, http.Header, string) {
		entered <- struct{}{}
		<-release
		return 200, nil, chatOK
	})
	t.Cleanup(releaseOnce)
	cfg := baseConfig(up.srv.URL, "a")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.http.URL+"/v1/chat/completions", strings.NewReader(chatReq("cleanup")))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-entered
	cancel()
	<-done
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, logs := e.api("GET", "/api/logs", ""); strings.Contains(logs, `"status":499`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no log entry with status 499")
		}
		time.Sleep(10 * time.Millisecond)
	}
	releaseOnce()
	// The slot is free again and the account is not judged.
	if a := e.chatState("groq", "m1", "a"); a.inflight != 0 || a.Errors != 0 || !a.CooldownUntil.IsZero() {
		t.Errorf("state after the abort: %+v", a)
	}
}

// shortChatLimits sets the chat attempt limit and the total budget for one test.
func shortChatLimits(t *testing.T, attempt, total time.Duration) {
	oldAttempt, oldTotal := chatAttemptTimeout, chatTotalBudget
	chatAttemptTimeout, chatTotalBudget = attempt, total
	t.Cleanup(func() { chatAttemptTimeout, chatTotalBudget = oldAttempt, oldTotal })
}

// slowChatFake answers chatOK, except that the models in slow never answer while the test runs.
func slowChatFake(t *testing.T, slow ...string) *chatFake {
	release := make(chan struct{})
	up := newChatFake(t, func(c chatCall) (int, http.Header, string) {
		if slices.Contains(slow, c.model()) {
			<-release
		}
		return 200, nil, chatOK
	})
	t.Cleanup(func() { close(release) }) // runs before the fake closes
	return up
}

func TestChatSlowStepFailsOver(t *testing.T) {
	shortChatLimits(t, 50*time.Millisecond, 250*time.Millisecond)
	up := slowChatFake(t, "m1")
	cfg := baseConfig(up.srv.URL, "a")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}, {Provider: "groq", Model: "m2"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	begin := time.Now()
	status, body, _ := e.chat(chatReq("cleanup"), "")
	if elapsed := time.Since(begin); status != 200 || body != chatOK || elapsed >= chatTotalBudget {
		t.Fatalf("status %d after %v, want 200 inside the budget: %s", status, elapsed, body)
	}
	// The timeout is a server error of the slow step, so that step backs off and the next request skips it.
	if a := e.chatState("groq", "m1", "a"); a.inflight != 0 || a.Errors != 1 || !strings.Contains(a.LastError, "timeout") ||
		!a.CooldownUntil.Equal(e.clock.Now().Add(5*time.Second)) {
		t.Errorf("state of the slow step: %+v", a)
	}
	calls := len(up.accounts())
	if status, _, _ := e.chat(chatReq("cleanup"), ""); status != 200 || len(up.accounts()) != calls+1 || up.last().model() != "m2" {
		t.Errorf("second request: status %d, calls %d, want %d to m2", status, len(up.accounts()), calls+1)
	}
	// The log shows the trail of the failover; the second request, one try with 200, has none.
	_, logs := e.api("GET", "/api/logs", "")
	var l struct{ Entries []LogEntry }
	if err := json.Unmarshal([]byte(logs), &l); err != nil || len(l.Entries) != 2 || strings.Count(logs, `"tried"`) != 1 {
		t.Fatalf("logs %s (err %v)", logs, err)
	}
	tried := l.Entries[0].Tried
	if len(tried) != 2 || tried[0].Step != 1 || tried[0].Outcome != "timeout" || tried[0].Status != 0 || tried[0].UpstreamModel != "m1" ||
		!strings.Contains(tried[0].Error, "upstream timeout") || len(tried[0].Error) > 3*maxHopError ||
		tried[1].Step != 2 || tried[1].Outcome != "ok" || tried[1].Status != 200 || tried[1].Account != "a" || tried[1].Error != "" {
		t.Errorf("trail %+v", tried)
	}
}

func TestChatBudgetRunsOut(t *testing.T) {
	shortChatLimits(t, 50*time.Millisecond, 250*time.Millisecond)
	up := slowChatFake(t, "m1", "m2")
	cfg := baseConfig(up.srv.URL, "a")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}, {Provider: "groq", Model: "m2"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	begin := time.Now()
	status, body, _ := e.chat(chatReq("cleanup"), "")
	if elapsed := time.Since(begin); status != 504 || elapsed >= 2*chatTotalBudget {
		t.Fatalf("status %d after %v, want 504 at the end of the budget: %s", status, elapsed, body)
	}
	var out apiError
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Error.Type != "server_error" || !strings.Contains(out.Error.Message, "groq/a: upstream timeout") {
		t.Errorf("body %s (err %v)", body, err)
	}
	if n := len(up.accounts()); n != 2 {
		t.Errorf("%d upstream calls, want one per step", n)
	}
	_, logs := e.api("GET", "/api/logs", "")
	var l struct{ Entries []LogEntry }
	if err := json.Unmarshal([]byte(logs), &l); err != nil || len(l.Entries) != 1 {
		t.Fatalf("logs %s (err %v)", logs, err)
	}
	if got := l.Entries[0]; got.Status != 504 || got.Attempts != 2 || !strings.Contains(got.Error, "upstream timeout") {
		t.Errorf("log entry %+v", got)
	}
}

func TestChatMaxConcurrent(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	up := newChatFake(t, func(c chatCall) (int, http.Header, string) {
		if c.model() == "m1" {
			entered <- struct{}{}
			<-release
		}
		return 200, nil, chatOK
	})
	t.Cleanup(releaseOnce)
	cfg := baseConfig(up.srv.URL, "a")
	cfg.Providers["groq"].Accounts[0].MaxConcurrent = 1
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1"}}
	cfg.Models["other"] = []config.Target{{Provider: "groq", Model: "m2"}}
	e := newEnv(t, cfg, "127.0.0.1:8330")

	first := make(chan int, 1)
	go func() { s, _, _ := e.chat(chatReq("cleanup"), ""); first <- s }()
	<-entered
	// max_concurrent counts per account and upstream model: m1 is busy, m2 is not.
	if status, _, h := e.chat(chatReq("cleanup"), ""); status != 429 || h.Get("Retry-After") == "" {
		t.Errorf("busy model: status %d Retry-After %q", status, h.Get("Retry-After"))
	}
	if status, _, _ := e.chat(chatReq("other"), ""); status != 200 {
		t.Errorf("other model: status %d", status)
	}
	releaseOnce()
	if s := <-first; s != 200 {
		t.Errorf("first request: status %d", s)
	}
}

// TestChatStatesFollowTheAccount checks the chat states in the status API, and that reset, rename,
// key change and delete treat them like the transcription state of the account.
func TestChatStatesFollowTheAccount(t *testing.T) {
	up := newChatFake(t, func(c chatCall) (int, http.Header, string) {
		if c.Account == key("a") {
			return 429, http.Header{"Retry-After": {"600"}}, `{"error":{"message":"rate limited"}}`
		}
		return 200, nil, chatOK
	})
	const model = "openai/gpt-oss-20b"
	cfg := baseConfig(up.srv.URL, "a", "b", "c")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: model}}
	e := newEnv(t, cfg, "127.0.0.1:8330")
	if status, _, _ := e.chat(chatReq("cleanup"), ""); status != 200 {
		t.Fatal("request failed")
	}
	call := func(method, path, body string, want int) {
		t.Helper()
		if status, out := e.api(method, path, body); status != want {
			t.Fatalf("%s %s: status %d %s", method, path, status, out)
		}
	}
	setChat := func(name string, fn func(a *account)) {
		e.srv.mu.Lock()
		fn(e.srv.acct(chatGroup("groq", model), name))
		e.srv.mu.Unlock()
	}
	hasKey := func(suffix string) bool {
		e.srv.mu.Lock()
		defer e.srv.mu.Unlock()
		for k := range e.srv.accounts {
			if strings.HasSuffix(k, suffix) {
				return true
			}
		}
		return false
	}

	// Account a failed for this model, b served it, and c was never used, so it is not listed,
	// but it is the account that the router picks next for this model.
	rows := e.providerStatus("groq").Chat
	if next := e.providerStatus("groq").ChatNext; len(next) != 1 || next[model] != "c" {
		t.Errorf("chat_next %v", next)
	}
	if len(rows) != 2 || rows[0].Account != "a" || rows[0].Model != model || !rows[0].CooldownUntil.Equal(e.clock.Now().Add(600*time.Second)) ||
		rows[0].Requests != 1 || rows[0].Errors != 1 || !strings.Contains(rows[0].LastError, "HTTP 429") ||
		rows[1].Account != "b" || rows[1].Requests != 1 || rows[1].Errors != 0 || !rows[1].CooldownUntil.IsZero() || rows[1].Invalid {
		t.Fatalf("chat rows %+v", rows)
	}
	if _, out := e.api("GET", "/api/status", ""); strings.Contains(out, `"state":"cooldown"`) {
		t.Errorf("the chat cooldown must not show as a state of the account: %s", out)
	}

	call("POST", "/api/providers/groq/accounts/a/reset", "", 200)
	if rows := e.providerStatus("groq").Chat; !rows[0].CooldownUntil.IsZero() {
		t.Errorf("reset kept the chat cooldown: %+v", rows[0])
	}

	// A rename moves the chat states with the account.
	setChat("a", func(a *account) { a.Invalid, a.CooldownUntil = true, e.clock.Now().Add(time.Hour) })
	call("PUT", "/api/providers/groq/accounts/a", `{"name":"a2"}`, 200)
	rows = e.providerStatus("groq").Chat
	if len(rows) != 2 || rows[0].Account != "a2" || !rows[0].Invalid || rows[0].CooldownUntil.IsZero() || rows[0].Requests != 1 || hasKey("/"+model+"/a") {
		t.Errorf("rows after the rename %+v", rows)
	}

	// A new key clears the invalid mark and the cooldown.
	call("PUT", "/api/providers/groq/accounts/a2", `{"api_key":"new-key-0123456789abcdef"}`, 200)
	if rows := e.providerStatus("groq").Chat; rows[0].Invalid || !rows[0].CooldownUntil.IsZero() {
		t.Errorf("a new key kept the chat state: %+v", rows[0])
	}

	// A deleted account leaves no chat state, so an account with the same name starts clean.
	call("DELETE", "/api/providers/groq/accounts/a2", "", 200)
	if rows := e.providerStatus("groq").Chat; len(rows) != 1 || rows[0].Account != "b" || hasKey("/"+model+"/a2") {
		t.Errorf("rows after the delete %+v", rows)
	}
	call("POST", "/api/providers/groq/accounts", `{"name":"a2","api_key":"gsk_another_key_value_9876"}`, 201)
	if rows := e.providerStatus("groq").Chat; len(rows) != 1 {
		t.Errorf("rows after the account came back %+v", rows)
	}

	// A model that left the config is no longer listed.
	call("PUT", "/api/models/cleanup", `{"targets":[{"provider":"groq","model":"other-model"}]}`, 200)
	if p := e.providerStatus("groq"); len(p.Chat) != 0 || len(p.ChatNext) != 0 {
		t.Errorf("chat states of a model that left the config: %+v %v", p.Chat, p.ChatNext)
	}
}

func TestChatStateSurvivesRestart(t *testing.T) {
	up := newChatFake(t, rateLimitedAccountA)
	cfg := baseConfig(up.srv.URL, "a", "b")
	cfg.Models["cleanup"] = []config.Target{{Provider: "groq", Model: "m1", Params: json.RawMessage(`{"reasoning_effort":"low"}`)}}
	e := newEnv(t, cfg, "127.0.0.1:8330")
	if status, _, _ := e.chat(chatReq("cleanup"), ""); status != 200 {
		t.Fatal("first request failed")
	}
	until := e.chatState("groq", "m1", "a").CooldownUntil
	e.restart()
	if a := e.chatState("groq", "m1", "a"); !a.CooldownUntil.Equal(until) || a.Errors != 1 || e.chatState("groq", "m1", "b").Requests != 1 {
		t.Fatalf("state after the restart: %+v", a)
	}
	e.clock.Add(time.Minute)
	if status, _, _ := e.chat(chatReq("cleanup"), ""); status != 200 || fmt.Sprint(up.accounts()) != fmt.Sprint([]string{key("a"), key("b"), key("b")}) {
		t.Errorf("status %d, calls %v: a must still cool down after the restart", status, up.accounts())
	}
	if !strings.Contains(string(up.last().Body), `"reasoning_effort":"low"`) {
		t.Errorf("params lost after the restart: %s", up.last().Body)
	}
}

// rateLimitedAccountA answers 429 with Retry-After 600 to account a, and 200 to the others.
func rateLimitedAccountA(c chatCall) (int, http.Header, string) {
	if c.Account == key("a") {
		return 429, http.Header{"Retry-After": {"600"}}, `{"error":{"message":"rate limited"}}`
	}
	return 200, nil, chatOK
}

// TestChatParamsThroughModelsAPI checks that the management API and the saved config keep params.
func TestChatParamsThroughModelsAPI(t *testing.T) {
	e := newEnv(t, baseConfig("http://unused.invalid", "a"), "127.0.0.1:8330")
	put := `{"targets":[{"provider":"groq","model":"m1","params":{"reasoning_effort":"low","temperature":null}},{"provider":"groq","model":"m2"}]}`
	if status, out := e.api("PUT", "/api/models/cleanup", put); status != 200 {
		t.Fatalf("PUT: %d %s", status, out)
	}
	for _, bad := range []string{
		`{"targets":[{"provider":"groq","model":"m1","params":"low"}]}`,
		`{"targets":[{"provider":"groq","model":"m1","params":[1]}]}`,
	} {
		if status, out := e.api("PUT", "/api/models/bad", bad); status != 400 || !strings.Contains(out, "params: must be a JSON object") {
			t.Errorf("PUT %s: %d %s", bad, status, out)
		}
	}
	saved, _, err := config.Load(e.path)
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if ts := saved.Models["cleanup"]; len(ts) != 2 || json.Unmarshal(ts[0].Params, &p) != nil || p["reasoning_effort"] != "low" || p["temperature"] != nil || len(p) != 2 || len(ts[1].Params) != 0 {
		t.Errorf("saved targets %+v", saved.Models["cleanup"])
	}
	_, out := e.api("GET", "/api/status", "")
	var st struct {
		Models []struct {
			Name    string
			Targets []config.Target
		}
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatal(err)
	}
	for _, m := range st.Models {
		if m.Name == "cleanup" && (len(m.Targets) != 2 || !strings.Contains(string(m.Targets[0].Params), `"reasoning_effort"`)) {
			t.Errorf("status targets %+v", m.Targets)
		}
	}
}
