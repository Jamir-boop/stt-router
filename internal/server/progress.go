package server

// The progress file tells a desktop indicator how a local batch transcription goes. It is
// $XDG_RUNTIME_DIR/stt-router/progress.json, replaced atomically on each write.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Jamir-boop/stt-router/internal/config"
)

// Variables, so tests can shorten them.
var (
	progressInterval = 250 * time.Millisecond // at most about 4 writes per second per request
	progressLinger   = 10 * time.Second       // the final state stays this long, then the file goes
)

const (
	progressTranscribing = "transcribing"
	progressRetrying     = "retrying"
	progressDone         = "done"
	progressFailed       = "failed"
	progressTimeFormat   = "2006-01-02T15:04:05.000Z07:00"
	progressMaxError     = 200
)

type progressState struct {
	ID           string  `json:"id"`
	State        string  `json:"state"`
	PartsDone    int     `json:"parts_done"`
	PartsTotal   int     `json:"parts_total"`
	AudioSeconds float64 `json:"audio_seconds"`
	StartedAt    string  `json:"started_at"`
	UpdatedAt    string  `json:"updated_at"`
	Error        string  `json:"error,omitempty"`
}

// progress writes the progress file for one request. A nil *progress writes nothing.
type progress struct {
	s    *Server
	path string

	mu       sync.Mutex
	st       progressState
	last     time.Time   // of the last write
	timer    *time.Timer // a coalesced write that is waiting
	finished bool
	logged   bool // a write failure was logged
}

// startProgress writes the first state and returns the writer, or nil when XDG_RUNTIME_DIR is empty.
func (s *Server) startProgress(partsTotal int, audioSeconds float64) *progress {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return nil
	}
	b := make([]byte, 8)
	rand.Read(b)
	now := s.now().Format(progressTimeFormat)
	p := &progress{s: s, path: filepath.Join(dir, "stt-router", "progress.json"), st: progressState{
		ID: hex.EncodeToString(b), State: progressTranscribing, PartsTotal: partsTotal,
		AudioSeconds: audioSeconds, StartedAt: now, UpdatedAt: now}}
	// shortcut: when two local requests overlap, the newest owns the file and the older one stops
	// writing; give each request its own file if the desktop ever shows more than one.
	s.progressMu.Lock()
	s.progressOwner, s.progressPath = p.st.ID, p.path
	s.progressMu.Unlock()
	p.mu.Lock()
	p.writeLocked()
	p.mu.Unlock()
	return p
}

// retrying marks a failed attempt after which the router tries another account or target.
func (p *progress) retrying() {
	p.update(func(st *progressState) { st.State = progressRetrying })
}

// partDone counts one finished part.
func (p *progress) partDone() {
	p.update(func(st *progressState) { st.PartsDone++; st.State = progressTranscribing })
}

// finish writes the final state and removes the file progressLinger later.
func (p *progress) finish(ok bool, errMsg string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finished = true
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.st.State = progressDone
	if !ok {
		p.st.State = progressFailed
		if len(errMsg) > progressMaxError {
			errMsg = errMsg[:progressMaxError]
		}
		p.st.Error = errMsg
	}
	p.writeLocked()
	time.AfterFunc(progressLinger, func() { p.s.removeProgress(p.path, p.st.ID) })
}

// update changes the state and writes it now, or at most progressInterval after the last write.
func (p *progress) update(change func(*progressState)) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished {
		return
	}
	change(&p.st)
	if p.timer != nil {
		return // the waiting write takes this change too
	}
	if wait := progressInterval - time.Since(p.last); wait > 0 {
		p.timer = time.AfterFunc(wait, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.timer != nil && !p.finished {
				p.timer = nil
				p.writeLocked()
			}
		})
		return
	}
	p.writeLocked()
}

// writeLocked replaces the file with the state, while this request owns it. Call with p.mu held.
func (p *progress) writeLocked() {
	p.last = time.Now()
	p.st.UpdatedAt = p.s.now().Format(progressTimeFormat)
	b, _ := json.Marshal(p.st)
	s := p.s
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	if s.progressOwner != p.st.ID {
		return
	}
	if err := config.WriteFileAtomic(p.path, b); err != nil {
		if !p.logged {
			p.logged = true
			s.opts.Logger.Printf("progress file: %v", err)
		}
		return
	}
	if s.onProgress != nil {
		s.onProgress(b)
	}
}

// removeProgress removes the progress file if it still holds the request id.
func (s *Server) removeProgress(path, id string) {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var st progressState
	if json.Unmarshal(b, &st) == nil && st.ID == id {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.opts.Logger.Printf("progress file: %v", err)
		}
	}
}
