package upstream

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestChatBody(t *testing.T) {
	var client map[string]json.RawMessage
	const in = `{"model":"cleanup","messages":[{"role":"user","content":"a & b < c"}],"temperature":0.2,
		"reasoning_effort":"high","thinking":{"budget":5},"n":1}`
	if err := json.Unmarshal([]byte(in), &client); err != nil {
		t.Fatal(err)
	}
	// check builds the body for params and compares it with want as JSON values.
	check := func(name, params, want string) {
		t.Helper()
		b, err := ChatBody(client, "up/model", json.RawMessage(params))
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

	check("no params", "", `{"model":"up/model","messages":[{"role":"user","content":"a & b < c"}],"temperature":0.2,
		"reasoning_effort":"high","thinking":{"budget":5},"n":1}`)
	// A params key replaces the whole value (shallow merge), a new key is added, and a null deletes a key.
	check("merge", `{"reasoning_effort":"low","thinking":{"type":"disabled"},"top_p":0.5,"temperature":null,"absent":null}`,
		`{"model":"up/model","messages":[{"role":"user","content":"a & b < c"}],"reasoning_effort":"low",
		"thinking":{"type":"disabled"},"top_p":0.5,"n":1}`)
	check("empty params", `{}`, `{"model":"up/model","messages":[{"role":"user","content":"a & b < c"}],"temperature":0.2,
		"reasoning_effort":"high","thinking":{"budget":5},"n":1}`)
	check("params set the model", `{"model":"other","n":null,"messages":null,"temperature":null,"reasoning_effort":null,"thinking":null}`,
		`{"model":"other"}`)

	// The client body is not changed, so the next target starts from it.
	if string(client["model"]) != `"cleanup"` || string(client["temperature"]) != "0.2" || len(client) != 6 {
		t.Errorf("client body changed: %v", client)
	}
	for _, bad := range []string{`[1]`, `"x"`, `{`} {
		if _, err := ChatBody(client, "m", json.RawMessage(bad)); err == nil || !strings.Contains(err.Error(), "params") {
			t.Errorf("params %s: err = %v, want a params error", bad, err)
		}
	}
}

func TestNewChatRequest(t *testing.T) {
	req, err := NewChatRequest(context.Background(), "http://x/v1", "k", "stt-router/test", []byte(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(req.Body)
	if req.Method != "POST" || req.URL.String() != "http://x/v1/chat/completions" || string(b) != `{"model":"m"}` || req.ContentLength != int64(len(b)) {
		t.Errorf("request %s %s body %q length %d", req.Method, req.URL, b, req.ContentLength)
	}
	for k, v := range map[string]string{
		"Authorization": "Bearer k", "User-Agent": "stt-router/test", "Content-Type": "application/json", "Accept": "application/json",
	} {
		if got := req.Header.Get(k); got != v {
			t.Errorf("header %s = %q, want %q", k, got, v)
		}
	}
	rc, _ := req.GetBody()
	if again, _ := io.ReadAll(rc); string(again) != string(b) {
		t.Error("GetBody gives a different body")
	}
}
