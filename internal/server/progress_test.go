package server

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// progressWrites records every progress write of a server.
type progressWrites struct {
	mu  sync.Mutex
	got []progressState
}

func watchProgress(e *env) *progressWrites {
	pw := &progressWrites{}
	e.srv.onProgress = func(b []byte) {
		var st progressState
		if err := json.Unmarshal(b, &st); err != nil {
			e.t.Errorf("progress %s: %v", b, err)
		}
		pw.mu.Lock()
		pw.got = append(pw.got, st)
		pw.mu.Unlock()
	}
	return pw
}

func (pw *progressWrites) states() []progressState {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return append([]progressState(nil), pw.got...)
}

// setProgressTiming sets the write interval and the linger time for one test.
func setProgressTiming(t *testing.T, interval, linger time.Duration) {
	oldI, oldL := progressInterval, progressLinger
	progressInterval, progressLinger = interval, linger
	t.Cleanup(func() { progressInterval, progressLinger = oldI, oldL })
}

func readProgress(t *testing.T, path string) (progressState, bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return progressState{}, false
	}
	var st progressState
	if err != nil || json.Unmarshal(b, &st) != nil {
		t.Fatalf("progress file %q: %v", b, err)
	}
	return st, true
}

func TestProgressStates(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	setProgressTiming(t, 0, 200*time.Millisecond)
	st := &sizeStub{hook: func(_ *http.Request, n int, _ int64) (int, string) {
		if n == 0 {
			return 503, "down" // one retry
		}
		return 0, ""
	}}
	e := splitEnv(t, st, "a", "b")
	pw := watchProgress(e)
	file := toneWAV(3 << 20)
	w, _ := parseWAV(bytes.NewReader(file), int64(len(file)))
	if status, body := e.postStream("whisper", "", file); status != 200 {
		t.Fatalf("status %d %s", status, body)
	}
	got := pw.states()
	first, final := got[0], got[len(got)-1]
	parts := first.PartsTotal
	if first.State != "transcribing" || first.PartsDone != 0 || parts < 4 || first.AudioSeconds != w.seconds(w.dataLen) || len(first.ID) != 16 {
		t.Errorf("first %+v", first)
	}
	if final.State != "done" || final.PartsDone != parts || final.Error != "" {
		t.Errorf("final %+v", final)
	}
	retried, done := false, 0
	for _, s := range got {
		if s.ID != first.ID || s.StartedAt != first.StartedAt || s.PartsTotal != parts || s.PartsDone < done {
			t.Errorf("write %+v after %+v", s, first)
		}
		done = s.PartsDone
		retried = retried || s.State == "retrying"
		if _, err := time.Parse("2006-01-02T15:04:05.000Z07:00", s.UpdatedAt); err != nil || !strings.Contains(s.UpdatedAt, ".") {
			t.Errorf("updated_at %q: %v", s.UpdatedAt, err)
		}
	}
	if !retried {
		t.Errorf("no retrying state in %+v", got)
	}

	// The file holds the final state: 0600, in a 0700 directory, with no temp file left.
	path := filepath.Join(dir, "stt-router", "progress.json")
	if fs, ok := readProgress(t, path); !ok || fs.State != "done" || fs.ID != first.ID {
		t.Fatalf("file %+v %v", fs, ok)
	}
	fi, _ := os.Stat(path)
	di, _ := os.Stat(filepath.Dir(path))
	if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Errorf("modes file %v dir %v", fi.Mode(), di.Mode())
	}
	if left, _ := os.ReadDir(filepath.Dir(path)); len(left) != 1 {
		t.Errorf("files %v", left)
	}
	// It goes after the linger time.
	deadline := time.Now().Add(5 * time.Second)
	for _, ok := readProgress(t, path); ok; _, ok = readProgress(t, path) {
		if time.Now().After(deadline) {
			t.Fatal("progress file not removed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestProgressFailedAndCoalesced(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	setProgressTiming(t, time.Hour, time.Hour) // only the first and the final write go out now
	st := &sizeStub{hook: func(*http.Request, int, int64) (int, string) { return 503, `{"error":{"message":"down"}}` }}
	e := splitEnv(t, st, "a", "b")
	pw := watchProgress(e)
	if status, _ := e.postStream("whisper", "", toneWAV(3<<20)); status != 429 {
		t.Fatalf("status %d", status)
	}
	got := pw.states()
	if len(got) != 2 || got[0].State != "transcribing" || got[1].State != "failed" || got[1].Error == "" ||
		strings.Contains(got[1].Error, key("a")) {
		t.Fatalf("writes %+v", got)
	}
	// Shutdown removes the file of this router.
	path := filepath.Join(dir, "stt-router", "progress.json")
	if _, ok := readProgress(t, path); !ok {
		t.Fatal("no progress file")
	}
	e.http.Close()
	e.srv.Close()
	if _, ok := readProgress(t, path); ok {
		t.Error("shutdown left the progress file")
	}
}

func TestProgressOnlyForLoopback(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	e := newEnv(t, baseConfig(newFake(t, ok).srv.URL, "a"), "127.0.0.1:8330")
	pw := watchProgress(e)
	// A LAN client, and the realtime endpoint, whose in-process request has no peer address.
	for _, peer := range []string{"192.168.1.7:5555", ""} {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		mw.WriteField("model", "whisper")
		fw, _ := mw.CreateFormFile("file", "a.ogg")
		fw.Write([]byte("OggS"))
		mw.Close()
		req := httptest.NewRequest("POST", "/v1/audio/transcriptions", &b)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.RemoteAddr = peer
		rec := httptest.NewRecorder()
		e.srv.handleTranscribe(rec, req)
		if rec.Code != 200 {
			t.Fatalf("peer %q: %d %s", peer, rec.Code, rec.Body)
		}
	}
	if got := pw.states(); len(got) != 0 {
		t.Errorf("progress for a non-loopback request: %+v", got)
	}
	// The loopback test client gets progress, but not without XDG_RUNTIME_DIR.
	e.simple("whisper", "")
	if n := len(pw.states()); n == 0 {
		t.Error("no progress for a loopback request")
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	before := len(pw.states())
	if status, _, _ := e.simple("whisper", ""); status != 200 || len(pw.states()) != before {
		t.Error("progress written without XDG_RUNTIME_DIR")
	}
}

func TestProgressRemovalNeedsSameID(t *testing.T) {
	dir := t.TempDir()
	e := newEnv(t, baseConfig("http://127.0.0.1:1", "a"), "127.0.0.1:8330")
	path := filepath.Join(dir, "progress.json")
	os.WriteFile(path, []byte(`{"id":"newer"}`), 0o600)
	e.srv.removeProgress(path, "older")
	if _, ok := readProgress(t, path); !ok {
		t.Fatal("removed the file of a newer request")
	}
	e.srv.removeProgress(path, "newer")
	if _, ok := readProgress(t, path); ok {
		t.Fatal("not removed")
	}

	// Of two overlapping requests, the newest owns the file; the older one writes no more.
	t.Setenv("XDG_RUNTIME_DIR", dir)
	setProgressTiming(t, 0, time.Hour)
	pw := watchProgress(e)
	older := e.srv.startProgress(1, 0)
	newer := e.srv.startProgress(1, 0)
	older.finish(true, "")
	if got := pw.states(); len(got) != 2 || got[1].ID != newer.st.ID {
		t.Errorf("writes %+v", got)
	}
}
