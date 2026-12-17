package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jamir-boop/stt-router/internal/config"
)

// stubCall is one upload that a sizeStub saw.
type stubCall struct {
	provider, account string
	size              int64
}

// sizeStub is a fake upstream for big uploads: it counts the file bytes and keeps none of them.
// Its answer has the part size in the text, so a test can check the order of the joined parts.
type sizeStub struct {
	mu    sync.Mutex
	calls []stubCall
	// hook, when set, runs for each call (n counts from 0); a status other than 0 is the answer.
	hook func(r *http.Request, n int, size int64) (int, string)
}

func (st *sizeStub) log() []stubCall {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]stubCall(nil), st.calls...)
}

// server starts a stub for one provider. With limitMB, it refuses bigger files like Groq's free tier.
func (st *sizeStub) server(t *testing.T, provider string, limitMB int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		var size int64
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			if p.FormName() == "file" || p.FormName() == "audio" {
				size, _ = io.Copy(io.Discard, p)
			}
		}
		acc := r.Header.Get("Authorization") + r.Header.Get("xi-api-key") + r.Header.Get("Ocp-Apim-Subscription-Key")
		acc = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(acc, "Bearer "), "key-"), "-0123456789abcdef")
		st.mu.Lock()
		n := len(st.calls)
		st.calls = append(st.calls, stubCall{provider, acc, size})
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if st.hook != nil {
			if status, body := st.hook(r, n, size); status != 0 {
				w.WriteHeader(status)
				io.WriteString(w, body)
				return
			}
		}
		if limitMB > 0 && size > int64(limitMB)<<20 {
			w.WriteHeader(413)
			io.WriteString(w, `{"error":{"message":"Request Entity Too Large","type":"invalid_request_error","code":"request_too_large"}}`)
			return
		}
		secs := float64(size-wavHeaderSize) / 32000
		switch provider {
		case "groq":
			fmt.Fprintf(w, `{"text":" p%d","language":"english","duration":%g,"segments":[{"id":0,"start":0,"end":%g,"text":" p%d"}],"words":[{"word":"p%d","start":0.25,"end":0.5}]}`,
				size, secs, secs, size, size)
		case "eleven":
			fmt.Fprintf(w, `{"language_code":"eng","text":"e%d","audio_duration_secs":%g,"words":[{"text":"e%d","start":0,"end":%g,"type":"word"}]}`, size, secs, size, secs)
		default:
			fmt.Fprintf(w, `{"durationMilliseconds":%d,"combinedPhrases":[{"text":"z%d"}],"phrases":[]}`, int(secs*1000), size)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// liveLikeConfig mirrors the live model "auto": groq (groq-1 with max_file_mb, groq-2 without),
// then elevenlabs, then azure-speech with ffmpeg conversion.
func liveLikeConfig(t *testing.T, st *sizeStub, groqLimitMB int) *config.Config {
	cfg := baseConfig(st.server(t, "groq", groqLimitMB).URL, "groq-1", "groq-2")
	cfg.Providers["groq"].Accounts[0].MaxFileMB = groqLimitMB
	cfg.Providers["eleven"] = &config.Provider{Type: config.TypeElevenLabs, BaseURL: st.server(t, "eleven", 0).URL,
		Accounts: []*config.Account{{Name: "e1", APIKey: key("e1"), Enabled: true}}}
	cfg.Providers["azure"] = &config.Provider{Type: config.TypeAzureSpeech, BaseURL: st.server(t, "azure", 0).URL, Convert: config.ConvertFFmpeg,
		Accounts: []*config.Account{{Name: "z1", APIKey: key("z1"), Enabled: true}}}
	cfg.Models["auto"] = []config.Target{{Provider: "groq", Model: "whisper-large-v3-turbo"},
		{Provider: "eleven", Model: "scribe_v3"}, {Provider: "azure", Model: "MAI-Transcribe-2.5"}}
	cfg.MaxUploadMB = 1024
	return cfg
}

// toneWAV returns a 16 kHz mono WAV of about size bytes: 20 s of tone, then 1 s of silence, repeated.
func toneWAV(size int) []byte {
	block := append(pcmTone(16000, 440, 20000, 0.5), pcmSilence(16000, 1000)...)
	pcm := make([]byte, 0, size)
	for len(pcm) < size-wavHeaderSize {
		pcm = append(pcm, block[:min(len(block), size-wavHeaderSize-len(pcm))]...)
	}
	return wavPCM(pcm, 16000)
}

// postStream posts a multipart upload without a second copy of it in memory.
func (e *env) postStream(model, format string, file []byte) (int, string) {
	e.t.Helper()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		mw.WriteField("model", model)
		if format != "" {
			mw.WriteField("response_format", format)
		}
		fw, _ := mw.CreateFormFile("file", "audio.wav")
		fw.Write(file)
		pw.CloseWithError(mw.Close())
	}()
	req, _ := http.NewRequest("POST", e.http.URL+"/v1/audio/transcriptions", pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (e *env) lastLog() LogEntry {
	e.t.Helper()
	l := e.srv.logTail()
	if len(l) == 0 {
		e.t.Fatal("no log entry")
	}
	return l[len(l)-1]
}

// TestLongWAVStaysOnGroq is the step 0 regression. Before the split, a 30 MB or 120 MB WAV for
// "auto" skipped groq-1 (max_file_mb 25), went whole to groq-2, and its 413 reached the client.
func TestLongWAVStaysOnGroq(t *testing.T) {
	for _, mb := range []int{30, 120} {
		st := &sizeStub{}
		e := newEnv(t, liveLikeConfig(t, st, 25), "127.0.0.1:8330")
		file := toneWAV(mb << 20)
		status, body := e.postStream("auto", "", file)
		if status != 200 {
			t.Fatalf("%d MB: status %d %.300s", mb, status, body)
		}
		calls := st.log()
		var sum int64
		used := map[string]bool{}
		for _, c := range calls {
			if c.provider != "groq" || c.size > 25<<20 {
				t.Errorf("%d MB: %s/%s got %d bytes", mb, c.provider, c.account, c.size)
			}
			sum += c.size - wavHeaderSize
			used[c.account] = true
		}
		if sum != int64(len(file)-wavHeaderSize) || !used["groq-1"] || !used["groq-2"] {
			t.Errorf("%d MB: parts carry %d of %d data bytes, accounts %v", mb, sum, len(file)-wavHeaderSize, used)
		}
		if l := e.lastLog(); l.Attempts != len(calls) || l.UploadBytes != int64(len(file)) || l.Status != 200 {
			t.Errorf("%d MB: log %+v, %d calls", mb, l, len(calls))
		}
	}
}

func Test413TriesNextAccountAndTarget(t *testing.T) {
	st := &sizeStub{}
	e := newEnv(t, liveLikeConfig(t, st, 25), "127.0.0.1:8330")
	// Not a WAV, so it is not split: groq-1 is skipped, groq-2 answers 413, ElevenLabs takes it.
	ogg := append([]byte("OggS\x00\x02\x00\x00"), make([]byte, 26<<20)...)
	status, body := e.postStream("auto", "text", ogg)
	if status != 200 || body != fmt.Sprintf("e%d\n", len(ogg)) {
		t.Fatalf("status %d %.300s", status, body)
	}
	calls := st.log()
	if len(calls) != 2 || calls[0].account != "groq-2" || calls[1].provider != "eleven" {
		t.Fatalf("calls %+v", calls)
	}
	e.srv.mu.Lock()
	a := e.srv.acct("groq", "groq-2")
	if !a.CooldownUntil.IsZero() || a.Invalid {
		t.Errorf("a 413 must not cool or invalidate the account: %+v", a.accountState)
	}
	e.srv.mu.Unlock()
	if l := e.lastLog(); l.Attempts != 2 || l.Provider != "eleven" {
		t.Errorf("log %+v", l)
	}

	// When every account answers 413, the client gets 413.
	st = &sizeStub{hook: func(*http.Request, int, int64) (int, string) {
		return 413, `{"error":{"message":"Request Entity Too Large"}}`
	}}
	e = newEnv(t, baseConfig(st.server(t, "groq", 0).URL, "a", "b"), "127.0.0.1:8330")
	status, body, _ = e.simple("whisper", "")
	if status != 413 || !strings.Contains(body, "file_too_large") || len(st.log()) != 2 {
		t.Errorf("all 413: status %d %s, %d calls", status, body, len(st.log()))
	}
}

// splitEnv has model "whisper" on groq accounts a and b with max_file_mb 1, so a part is at most
// 0.95 MB (about 31 s of 16 kHz mono).
func splitEnv(t *testing.T, st *sizeStub, accounts ...string) *env {
	cfg := baseConfig(st.server(t, "groq", 0).URL, accounts...)
	for _, a := range cfg.Providers["groq"].Accounts {
		a.MaxFileMB = 1
	}
	return newEnv(t, cfg, "127.0.0.1:8330")
}

func TestSplitJoinsPartsInOrder(t *testing.T) {
	st := &sizeStub{}
	e := splitEnv(t, st, "a", "b")
	file := toneWAV(3 << 20)
	w, _ := parseWAV(bytes.NewReader(file), int64(len(file)))
	cuts, _ := cutPoints(bytes.NewReader(file), w, splitLimit(e.cfg, e.cfg.Models["whisper"]))
	if len(cuts) < 4 {
		t.Fatalf("cuts %v", cuts)
	}
	var texts []string
	for i := range cuts[1:] {
		texts = append(texts, fmt.Sprintf("p%d", cuts[i+1]-cuts[i]+wavHeaderSize))
	}

	status, body := e.postStream("whisper", "verbose_json", file)
	if status != 200 {
		t.Fatalf("status %d %s", status, body)
	}
	var v struct {
		Task     string  `json:"task"`
		Text     string  `json:"text"`
		Language string  `json:"language"`
		Duration float64 `json:"duration"`
		Segments []struct {
			ID    int     `json:"id"`
			Start float64 `json:"start"`
			End   float64 `json:"end"`
			Text  string  `json:"text"`
		} `json:"segments"`
		Words []struct {
			Word  string  `json:"word"`
			Start float64 `json:"start"`
			End   float64 `json:"end"`
		} `json:"words"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-6 }
	if v.Task != "transcribe" || v.Text != strings.Join(texts, " ") || v.Language != "english" ||
		!near(v.Duration, w.seconds(w.dataLen)) || len(v.Segments) != len(texts) || len(v.Words) != len(texts) {
		t.Fatalf("verbose_json %s", body)
	}
	for i, s := range v.Segments {
		start := w.seconds(cuts[i])
		if s.ID != i || !near(s.Start, start) || !near(s.End, w.seconds(cuts[i+1])) || s.Text != " "+texts[i] {
			t.Errorf("segment %d = %+v, want start %v", i, s, start)
		}
		if wd := v.Words[i]; wd.Word != texts[i] || !near(wd.Start, start+0.25) || !near(wd.End, start+0.5) {
			t.Errorf("word %d = %+v", i, wd)
		}
	}

	status, body = e.postStream("whisper", "srt", file)
	ts := func(sec float64) string {
		ms := int64(sec*1000 + 0.5)
		return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
	}
	want := fmt.Sprintf("2\n%s --> %s\n%s\n", ts(w.seconds(cuts[1])), ts(w.seconds(cuts[2])), texts[1])
	if status != 200 || !strings.Contains(body, want) {
		t.Errorf("srt %d %q, want it to contain %q", status, body, want)
	}

	l := e.lastLog()
	if l.Attempts != len(texts) || l.UploadBytes != int64(len(file)) || !near(l.AudioSeconds, w.seconds(w.dataLen)) || l.Error != "" {
		t.Errorf("log %+v", l)
	}
	e.srv.mu.Lock()
	total := e.srv.totals.All.AudioSeconds
	e.srv.mu.Unlock()
	if !near(total, 2*w.seconds(w.dataLen)) {
		t.Errorf("total audio %v, want %v (two requests)", total, 2*w.seconds(w.dataLen))
	}
}

func TestSplitSkipsSilentParts(t *testing.T) {
	st := &sizeStub{}
	e := splitEnv(t, st, "a", "b")
	pcm := append(pcmTone(16000, 440, 25000, 0.5), pcmSilence(16000, 40000)...)
	file := wavPCM(append(pcm, pcmTone(16000, 440, 25000, 0.5)...), 16000)
	status, body := e.postStream("whisper", "verbose_json", file)
	if status != 200 {
		t.Fatalf("status %d %s", status, body)
	}
	if n := len(st.log()); n != 2 {
		t.Fatalf("%d upstream calls, want 2: the middle part is silence", n)
	}
	var v struct {
		Duration float64 `json:"duration"`
		Segments []struct {
			Start float64 `json:"start"`
		} `json:"segments"`
	}
	json.Unmarshal([]byte(body), &v)
	if math.Abs(v.Duration-90) > 1e-6 || len(v.Segments) != 2 || v.Segments[1].Start < 60 || v.Segments[1].Start > 65 {
		t.Errorf("silent part must keep its time: %s", body)
	}
}

func TestSplitPartFailureCancelsOthers(t *testing.T) {
	canceled := make(chan struct{})
	st := &sizeStub{hook: func(r *http.Request, n int, _ int64) (int, string) {
		if n == 0 {
			<-r.Context().Done() // this part is in flight when the other fails
			close(canceled)
			return 500, ""
		}
		return 400, `{"error":{"message":"could not decode audio"}}`
	}}
	e := splitEnv(t, st, "a", "b")
	status, body := e.postStream("whisper", "", toneWAV(3<<20))
	if status != 400 || !strings.Contains(body, "could not decode audio") {
		t.Fatalf("status %d %s", status, body)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the part in flight was not canceled")
	}
	if n := len(st.log()); n != 2 {
		t.Errorf("%d upstream calls, want 2: no new part after a failure", n)
	}
	if l := e.lastLog(); l.Status != 400 || !strings.HasPrefix(l.Error, "part ") || !strings.Contains(l.Error, "could not decode audio") {
		t.Errorf("log %+v", l)
	}
	e.srv.mu.Lock()
	defer e.srv.mu.Unlock()
	for _, name := range []string{"a", "b"} {
		if a := e.srv.acct("groq", name); a.inflight != 0 || !a.CooldownUntil.IsZero() {
			t.Errorf("%s: %+v inflight %d", name, a.accountState, a.inflight)
		}
	}
}

func TestSplitParallelismIsBounded(t *testing.T) {
	var mu sync.Mutex
	inflight, peak := 0, 0
	st := &sizeStub{hook: func(*http.Request, int, int64) (int, string) {
		mu.Lock()
		inflight++
		peak = max(peak, inflight)
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		inflight--
		mu.Unlock()
		return 0, ""
	}}
	e := splitEnv(t, st, "a", "b", "off")
	e.srv.cfg.Load().Providers["groq"].Accounts[2].Enabled = false
	if status, body := e.postStream("whisper", "", toneWAV(4<<20)); status != 200 {
		t.Fatalf("status %d %s", status, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if peak != 2 || len(st.log()) < 4 {
		t.Errorf("peak %d parts in flight over %d calls, want 2 (the enabled accounts)", peak, len(st.log()))
	}
}

// TestParallelPartsUseSeparateConnections checks that two parts in flight at once to two accounts
// of one HTTP/2 upstream do not share one connection, so one stalled connection cannot fail both.
func TestParallelPartsUseSeparateConnections(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, _ := io.Copy(io.Discard, r.Body); n > 1<<10 { // the warm-up request does not wait
			arrived <- struct{}{}
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, groqOK)
	}))
	up.EnableHTTP2 = true
	up.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			mu.Lock()
			conns++
			mu.Unlock()
		}
	}
	up.StartTLS()
	t.Cleanup(up.Close)
	trust := up.Client().Transport.(*http.Transport).TLSClientConfig

	cfg := baseConfig(up.URL, "a", "b")
	for _, a := range cfg.Providers["groq"].Accounts {
		a.MaxFileMB = 1
	}
	e := newEnv(t, cfg, "127.0.0.1:8330")
	for _, name := range []string{"a", "b"} {
		e.srv.transport(accountKey("groq", name)).TLSClientConfig = trust.Clone()
	}
	// A warm connection is the normal case: dictation keeps one open.
	if status, body, _ := e.simple("whisper", ""); status != 200 {
		t.Fatalf("warm-up: %d %s", status, body)
	}
	done := make(chan int)
	go func() { status, _ := e.postStream("whisper", "", toneWAV(1800<<10)); done <- status }()
	<-arrived
	<-arrived // both parts are in flight
	close(release)
	if status := <-done; status != 200 {
		t.Fatalf("status %d", status)
	}
	mu.Lock()
	defer mu.Unlock()
	if conns != 2 {
		t.Errorf("%d connections for 2 parallel parts on 2 accounts, want 2", conns)
	}
}
