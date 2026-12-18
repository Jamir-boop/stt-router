package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadCreatesDefault(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	path := filepath.Join(dir, "config.json")
	c, created, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("created = false, want true")
	}
	if c.Listen != DefaultListen || len(c.Models) != 3 {
		t.Fatalf("unexpected default config: %+v", c)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("file mode = %o, want 600", fi.Mode().Perm())
		}
		di, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if di.Mode().Perm() != 0o700 {
			t.Errorf("dir mode = %o, want 700", di.Mode().Perm())
		}
	}
	// A second load reads the file and does not create it again.
	if _, created, err := Load(path); err != nil || created {
		t.Fatalf("second load: created=%v err=%v", created, err)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]struct {
		json string
		want string
	}{
		"bad type": {
			`{"providers":{"x":{"type":"foo","base_url":"https://a"}}}`,
			`providers.x.type "foo"`,
		},
		"bad url": {
			`{"providers":{"x":{"type":"openai","base_url":"ftp://a"}}}`,
			`providers.x.base_url`,
		},
		"missing key": {
			`{"providers":{"x":{"type":"openai","base_url":"https://a","accounts":[{"name":"a"}]}}}`,
			`api_key is required`,
		},
		"duplicate account": {
			`{"providers":{"x":{"type":"openai","base_url":"https://a","accounts":[{"name":"a","api_key":"k"},{"name":"a","api_key":"k"}]}}}`,
			`duplicate name "a"`,
		},
		"unknown provider in model": {
			`{"models":{"m":[{"provider":"nope","model":"x"}]}}`,
			`unknown provider "nope"`,
		},
		"empty chain": {
			`{"models":{"m":[]}}`,
			`needs at least one target`,
		},
		"params is an array": {
			`{"providers":{"x":{"type":"openai","base_url":"https://a"}},"models":{"m":[{"provider":"x","model":"y","params":["a"]}]}}`,
			`models.m[0].params: must be a JSON object`,
		},
		"params is null": {
			`{"providers":{"x":{"type":"openai","base_url":"https://a"}},"models":{"m":[{"provider":"x","model":"y","params":null}]}}`,
			`models.m[0].params: must be a JSON object`,
		},
		"params on elevenlabs": {
			`{"providers":{"x":{"type":"elevenlabs","base_url":"https://a"}},"models":{"m":[{"provider":"x","model":"y","params":{"a":1}}]}}`,
			`models.m[0].params: is valid only for providers of type "openai" or "anthropic"`,
		},
		"params on azure-speech": {
			`{"providers":{"x":{"type":"azure-speech","base_url":"https://a"}},"models":{"m":[{"provider":"x","model":"y","params":{"a":1}}]}}`,
			`models.m[0].params: is valid only for providers of type "openai"`,
		},
		"unknown field": {
			`{"listen":"127.0.0.1:1","bogus":1}`,
			`unknown field "bogus"`,
		},
		"unknown account field": {
			`{"providers":{"x":{"type":"openai","base_url":"https://a","accounts":[{"name":"a","api_key":"k","wieght":2}]}}}`,
			`unknown field "wieght"`,
		},
		"bad duration": {
			`{"request_timeout":"ten"}`,
			`invalid duration`,
		},
		"bad listen": {
			`{"listen":"8330"}`,
			`listen "8330"`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.json")
			if err := os.WriteFile(path, []byte(tc.json), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestTargetParams(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	body := `{"providers":{"g":{"type":"openai","base_url":"https://a"}},"models":{"m":[
		{"provider":"g","model":"x","params":{ "reasoning_effort": "low", "thinking": {"type":"disabled"}, "temperature": null }},
		{"provider":"g","model":"y","params":{}},
		{"provider":"g","model":"z"}]}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	// A saved and reloaded config, and a clone, keep the params, including a null.
	saved := filepath.Join(t.TempDir(), "saved.json")
	if err := Save(saved, c); err != nil {
		t.Fatal(err)
	}
	reloaded, _, err := Load(saved)
	if err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]*Config{"loaded": c, "reloaded": reloaded, "clone": c.Clone()} {
		var got []string
		for _, tg := range cfg.Models["m"] {
			var b bytes.Buffer
			if len(tg.Params) > 0 {
				if err := json.Compact(&b, tg.Params); err != nil {
					t.Fatal(err)
				}
			}
			got = append(got, b.String())
		}
		if want := `{"reasoning_effort":"low","thinking":{"type":"disabled"},"temperature":null}|{}|`; strings.Join(got, "|") != want {
			t.Errorf("%s: params %q, want %s", name, got, want)
		}
	}
	if b, _ := os.ReadFile(saved); strings.Count(string(b), `"params"`) != 2 {
		t.Errorf("a target without params must not write the key:\n%s", b)
	}
}

func TestEnvReferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	body := `{"providers":{"g":{"type":"openai","base_url":"https://a/","accounts":[{"name":"a","api_key":"env:STT_ROUTER_TEST_KEY"}]}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path); err == nil || !strings.Contains(err.Error(), "STT_ROUTER_TEST_KEY is not set") {
		t.Fatalf("err = %v, want missing env error", err)
	}
	t.Setenv("STT_ROUTER_TEST_KEY", "secret-from-env")
	c, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a := c.Providers["g"].Accounts[0]
	if a.APIKey != "env:STT_ROUTER_TEST_KEY" {
		t.Errorf("raw key = %q, the reference must stay in the config", a.APIKey)
	}
	if Resolve(a.APIKey) != "secret-from-env" {
		t.Errorf("resolved key = %q", Resolve(a.APIKey))
	}
	if !a.Enabled {
		t.Error("enabled must default to true")
	}
	if c.Providers["g"].BaseURL != "https://a" {
		t.Errorf("base_url = %q, want trailing slash removed", c.Providers["g"].BaseURL)
	}
}

// fakeFFmpegPath puts a file named ffmpeg on PATH; validation only looks it up.
func fakeFFmpegPath(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"ffmpeg", "ffmpeg.exe"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func TestExampleConfigIsValid(t *testing.T) {
	t.Setenv("GROQ_API_KEY_2", "x")
	t.Setenv("ANTHROPIC_API_KEY", "x")
	fakeFFmpegPath(t)
	c, created, err := Load(filepath.Join("..", "..", "config.example.json"))
	if err != nil || created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if len(c.Models["auto"]) != 2 || len(c.Providers["groq"].Accounts) != 2 || len(c.Providers["elevenlabs"].Accounts) != 2 {
		t.Fatalf("unexpected example config: %+v", c)
	}
	if a := c.Providers["azure"]; a == nil || a.Type != TypeAzureSpeech || a.Convert != ConvertFFmpeg ||
		len(c.Models["mai-transcribe-2.5"]) != 1 || c.Models["mai-transcribe-2.5"][0].Model != "MAI-Transcribe-2.5" {
		t.Fatalf("unexpected azure example: %+v %+v", a, c.Models["mai-transcribe-2"])
	}
	chain := c.Models["cleanup"]
	if tr := c.Providers["tokenrouter"]; tr == nil || tr.Type != TypeOpenAI || tr.BaseURL != "https://api.tokenrouter.com/v1" || len(tr.Accounts) != 1 {
		t.Fatalf("unexpected tokenrouter example: %+v", c.Providers["tokenrouter"])
	}
	if a := c.Providers["anthropic"]; a == nil || a.Type != TypeAnthropic || a.BaseURL != DefaultAnthropicURL || len(a.Accounts) != 1 {
		t.Fatalf("unexpected anthropic example: %+v", c.Providers["anthropic"])
	}
	for i, want := range []struct{ provider, model, params string }{
		{"tokenrouter", "deepseek/deepseek-v4.1-flash-1017-free", `{"thinking":{"type":"disabled"}}`},
		{"tokenrouter", "z-ai/glm-5.3-flash-free", `{"reasoning_effort":"low"}`},
		{"groq", "openai/gpt-oss-120b", `{"reasoning_effort":"low"}`},
		{"anthropic", "claude-opus-5-5", `{"output_config":{"effort":"low"}}`},
	} {
		var params bytes.Buffer
		if i < len(chain) {
			_ = json.Compact(&params, chain[i].Params)
		}
		if len(chain) != 4 || chain[i].Provider != want.provider || chain[i].Model != want.model || params.String() != want.params {
			t.Fatalf("cleanup[%d] = %+v, want %+v", i, chain, want)
		}
	}
}

func TestConvertOption(t *testing.T) {
	load := func(js string) error {
		path := filepath.Join(t.TempDir(), "c.json")
		if err := os.WriteFile(path, []byte(js), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := Load(path)
		return err
	}
	azure := func(convert string) string {
		return `{"providers":{"az":{"type":"azure-speech","base_url":"https://r.example.com","convert":"` + convert + `"}}}`
	}
	if err := load(azure("off")); err != nil {
		t.Errorf("off: %v", err)
	}
	if err := load(`{"providers":{"g":{"type":"openai","base_url":"https://a","convert":"off"}}}`); err == nil ||
		!strings.Contains(err.Error(), `providers.g.convert: is valid only for type "azure-speech"`) {
		t.Errorf("convert on openai: %v", err)
	}
	if err := load(azure("sox")); err == nil || !strings.Contains(err.Error(), `providers.az.convert "sox": must be "off" or "ffmpeg"`) {
		t.Errorf("unknown value: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if err := load(azure("ffmpeg")); err == nil || !strings.Contains(err.Error(), "ffmpeg is not on PATH") {
		t.Errorf("missing ffmpeg: %v", err)
	}
	fakeFFmpegPath(t)
	if err := load(azure("ffmpeg")); err != nil {
		t.Errorf("ffmpeg on PATH: %v", err)
	}
}

func TestIsLoopback(t *testing.T) {
	for in, want := range map[string]bool{
		"127.0.0.1:8330": true, "[::1]:8330": true, "localhost:1": true,
		"0.0.0.0:8330": false, ":8330": false, "192.168.1.2:80": false,
	} {
		if got := IsLoopback(in); got != want {
			t.Errorf("IsLoopback(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestFrameAncestors(t *testing.T) {
	load := func(origin string) error {
		path := filepath.Join(t.TempDir(), "c.json")
		if err := os.WriteFile(path, []byte(`{"frame_ancestors":["`+origin+`"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := Load(path)
		return err
	}
	for _, o := range []string{"http://127.0.0.1:8790", "https://dash.example.com", "http://localhost"} {
		if err := load(o); err != nil {
			t.Errorf("%q: %v", o, err)
		}
	}
	for _, o := range []string{
		"", "127.0.0.1:8790", "ftp://a", "http://", "http://a/", "http://a/path", "http://a?x=1", "http://a#f",
		"http://*.example.com", "*", "'self'", "http://u@a", "http://a:port", "HTTP://a", "http://a b", "http://a;b",
		"http://a:", "http://a:0", "http://a:70000", "http://[::1]:8790",
	} {
		if err := load(o); err == nil || !strings.Contains(err.Error(), "frame_ancestors[0]") {
			t.Errorf("%q: err = %v, want a frame_ancestors error", o, err)
		}
	}
}

func TestAnthropicProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	body := `{"providers":{"a":{"type":"anthropic","accounts":[{"name":"a1","api_key":"k"}]}},
		"models":{"cleanup":[{"provider":"a","model":"claude-opus-5-5","params":{"output_config":{"effort":"low"}}}]}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	// Without base_url the provider uses the Anthropic API, and params are valid for it.
	if p := c.Providers["a"]; p.BaseURL != DefaultAnthropicURL || string(c.Models["cleanup"][0].Params) == "" {
		t.Errorf("provider %+v, targets %+v", p, c.Models["cleanup"])
	}
}
