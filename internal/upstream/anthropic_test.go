package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAnthropicBody(t *testing.T) {
	// check translates in with params and compares the result with want as JSON values.
	check := func(name, in, params, want string) {
		t.Helper()
		var client map[string]json.RawMessage
		if err := json.Unmarshal([]byte(in), &client); err != nil {
			t.Fatal(err)
		}
		b, err := AnthropicBody(client, "claude-opus-5-5", json.RawMessage(params))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got, exp any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("%s: body %s: %v", name, b, err)
		}
		if err := json.Unmarshal([]byte(want), &exp); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, exp) {
			t.Errorf("%s: body %s, want %s", name, b, want)
		}
	}

	// System and developer messages join into "system"; the other keys of the client are dropped.
	check("system join", `{"model":"cleanup","messages":[
		{"role":"system","content":"Clean up the transcript."},
		{"role":"user","content":"um hello"},
		{"role":"developer","content":[{"type":"text","text":"Keep the language."}]},
		{"role":"assistant","content":"Hello."},
		{"role":"user","content":[{"type":"text","text":"part one"},{"type":"text","text":"part two"}]}],
		"temperature":0.2,"top_p":0.9,"top_k":5,"n":1,"response_format":{"type":"text"},"reasoning_effort":"high"}`, "",
		`{"model":"claude-opus-5-5","max_tokens":16000,"system":"Clean up the transcript.\n\nKeep the language.","messages":[
		{"role":"user","content":"um hello"},{"role":"assistant","content":"Hello."},{"role":"user","content":"part one\n\npart two"}]}`)
	check("max_tokens and stop string", `{"messages":[{"role":"user","content":"x"}],"max_tokens":50,"stop":"END"}`, "",
		`{"model":"claude-opus-5-5","max_tokens":50,"stop_sequences":["END"],"messages":[{"role":"user","content":"x"}]}`)
	check("max_completion_tokens wins, stop array", `{"messages":[{"role":"user","content":"x"}],"max_tokens":50,"max_completion_tokens":70,"stop":["a","b"]}`, "",
		`{"model":"claude-opus-5-5","max_tokens":70,"stop_sequences":["a","b"],"messages":[{"role":"user","content":"x"}]}`)
	check("null values are absent", `{"messages":[{"role":"user","content":"x"}],"max_tokens":null,"stop":null}`, "",
		`{"model":"claude-opus-5-5","max_tokens":16000,"messages":[{"role":"user","content":"x"}]}`)
	// The params merge like ChatBody: a key replaces the value, a new key is added, null deletes.
	check("params", `{"messages":[{"role":"user","content":"x"}],"temperature":0.2,"stop":"END"}`,
		`{"output_config":{"effort":"low"},"max_tokens":900,"stop_sequences":null,"temperature":null}`,
		`{"model":"claude-opus-5-5","max_tokens":900,"output_config":{"effort":"low"},"messages":[{"role":"user","content":"x"}]}`)

	for _, tc := range []struct{ in, want string }{
		{`{}`, "messages must be an array"},
		{`{"messages":"x"}`, "messages must be an array"},
		{`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`, `part type "image_url" is not supported`},
		{`{"messages":[{"role":"user","content":7}]}`, "messages[0].content: must be a string or an array of text parts"},
		{`{"messages":[{"role":"tool","content":"x"}]}`, `messages[0].role "tool"`},
		{`{"messages":[{"role":"user","content":"x"}],"max_tokens":0}`, "max_tokens must be a positive integer"},
		{`{"messages":[{"role":"user","content":"x"}],"max_tokens":"9"}`, "max_tokens must be a positive integer"},
		{`{"messages":[{"role":"user","content":"x"}],"stop":[1]}`, "stop must be a string or an array of strings"},
	} {
		var client map[string]json.RawMessage
		if err := json.Unmarshal([]byte(tc.in), &client); err != nil {
			t.Fatal(err)
		}
		_, err := AnthropicBody(client, "m", nil)
		var re *RequestError
		if !errors.As(err, &re) || !strings.Contains(re.Msg, tc.want) {
			t.Errorf("%s: err = %v, want a RequestError with %q", tc.in, err, tc.want)
		}
	}
	// Bad params are a config error, not a client error.
	client := map[string]json.RawMessage{"messages": json.RawMessage(`[]`)}
	var re *RequestError
	if _, err := AnthropicBody(client, "m", json.RawMessage(`[1]`)); err == nil || errors.As(err, &re) || !strings.Contains(err.Error(), "params") {
		t.Errorf("bad params: err = %v", err)
	}
}

func TestNewAnthropicRequest(t *testing.T) {
	req, err := NewAnthropicRequest(context.Background(), "https://api.example.com/v1/messages", "k", "stt-router/test", []byte(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(req.Body)
	if req.Method != "POST" || req.URL.String() != "https://api.example.com/v1/messages" || string(b) != `{"model":"m"}` || req.Header.Get("Authorization") != "" {
		t.Errorf("request %s %s body %q headers %v", req.Method, req.URL, b, req.Header)
	}
	for k, v := range map[string]string{
		"X-Api-Key": "k", "Anthropic-Version": "2026-10-21", "User-Agent": "stt-router/test", "Content-Type": "application/json",
	} {
		if got := req.Header.Get(k); got != v {
			t.Errorf("header %s = %q, want %q", k, got, v)
		}
	}
	get, err := NewAnthropicRequest(context.Background(), "https://api.example.com/v1/models?limit=1", "k", "ua", nil)
	if err != nil || get.Method != "GET" || get.Body != nil || get.Header.Get("X-Api-Key") != "k" {
		t.Errorf("GET request %+v, err %v", get, err)
	}
}

func TestChatFromAnthropic(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	const ok = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[
		{"type":"thinking","thinking":"hmm","signature":"x"},{"type":"text","text":"Hello, "},{"type":"text","text":"world."}],
		"stop_reason":"%s","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":3,"new_field":1},"extra":true}`
	for stop, finish := range map[string]string{"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length", "pause_turn": "stop"} {
		b, err := ChatFromAnthropic([]byte(strings.Replace(ok, "%s", stop, 1)), now)
		if err != nil {
			t.Fatalf("%s: %v", stop, err)
		}
		var got, want any
		_ = json.Unmarshal(b, &got)
		_ = json.Unmarshal([]byte(`{"id":"msg_1","object":"chat.completion","created":1800000000,"model":"claude-opus-5-5",
			"choices":[{"index":0,"message":{"role":"assistant","content":"Hello, world."},"finish_reason":"`+finish+`"}],
			"usage":{"prompt_tokens":13,"completion_tokens":5,"total_tokens":18}}`), &want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %s", stop, b)
		}
	}
	if _, err := ChatFromAnthropic([]byte(strings.Replace(ok, "%s", "refusal", 1)), now); !errors.Is(err, ErrRefused) {
		t.Errorf("refusal: err = %v", err)
	}
	for _, bad := range []string{`<html>`, `{}`, `{"type":"error","error":{"message":"x"}}`} {
		if _, err := ChatFromAnthropic([]byte(bad), now); err == nil || errors.Is(err, ErrRefused) {
			t.Errorf("%s: err = %v", bad, err)
		}
	}
}
