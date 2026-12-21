package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Jamir-boop/stt-router/internal/config"
	"github.com/Jamir-boop/stt-router/internal/upstream"
)

// Cooldown rules.
const (
	rateBase       = 30 * time.Second
	rateCap        = time.Hour
	serverBase     = 5 * time.Second
	serverCap      = 5 * time.Minute
	invalidPenalty = 24 * time.Hour
	saveDebounce   = 2 * time.Second
)

// accountState is the part of an account's runtime state that survives a restart.
type accountState struct {
	CooldownUntil time.Time `json:"cooldown_until,omitzero"`
	Invalid       bool      `json:"invalid,omitempty"`
	RateFails     int       `json:"rate_fails,omitempty"`
	ServerFails   int       `json:"server_fails,omitempty"`
	Requests      int64     `json:"requests"`
	Errors        int64     `json:"errors"`
	AudioSeconds  float64   `json:"audio_seconds"`
	LastUsed      time.Time `json:"last_used,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
	LastErrorAt   time.Time `json:"last_error_at,omitzero"`
	LastSuccessAt time.Time `json:"last_success_at,omitzero"` // also set by a successful Test
}

type account struct {
	accountState
	inflight int
	vt       float64 // weighted virtual time; the lowest goes next
}

// Counter is a set of request totals.
type Counter struct {
	Requests     int64   `json:"requests"`
	Success      int64   `json:"success"`
	AudioSeconds float64 `json:"audio_seconds"`
	LatencyMs    int64   `json:"latency_ms_sum"`
	// Answered counts the requests sent upstream at least once (attempts > 0), so a request refused
	// while every account cooled down does not lower the average latency. A state file from before
	// these fields loads them as zero.
	Answered          int64 `json:"answered"`
	AnsweredLatencyMs int64 `json:"answered_latency_ms_sum"`
}

// Totals are the request totals for today and for all time. ChatToday and ChatAll are the chat
// completions part of Today and All; they start at zero on an upgrade, so older chat requests
// stay in the speech part (Today or All minus the chat part).
type Totals struct {
	Day       string  `json:"day"`
	Today     Counter `json:"today"`
	All       Counter `json:"all"`
	ChatToday Counter `json:"chat_today"`
	ChatAll   Counter `json:"chat_all"`
}

// LogEntry is one line of the request log.
type LogEntry struct {
	Time          time.Time `json:"time"`
	ClientKey     string    `json:"client_key"`
	Kind          string    `json:"kind,omitempty"` // "chat" for chat completions; empty for transcriptions
	Model         string    `json:"model"`
	Provider      string    `json:"provider"`
	Account       string    `json:"account"`
	UpstreamModel string    `json:"upstream_model"`
	AudioSeconds  float64   `json:"audio_seconds"`
	UploadBytes   int64     `json:"upload_bytes"`
	LatencyMs     int64     `json:"latency_ms"`
	Attempts      int       `json:"attempts"`
	Status        int       `json:"status"`
	Error         string    `json:"error,omitempty"`
	// Tried is the attempt trail. It is empty for a request with one attempt and status 200, and it
	// is not saved in the state file.
	Tried []Hop `json:"tried,omitempty"`
}

// Limits of the attempt trail of one request.
const (
	maxHops     = 8
	maxHopError = 160 // characters
)

// Hop is one step of the attempt trail of a request: an attempt that was sent, or a step that had
// no free account.
type Hop struct {
	// shortcut: Step counts the targets that can serve the request kind, so it is the chain position
	// unless a chain mixes chat-only and speech-only providers; pass the chain index if one does.
	Step          int    `json:"step"`
	Provider      string `json:"provider"`
	Account       string `json:"account"` // empty for a "cooling" hop
	UpstreamModel string `json:"upstream_model"`
	Status        int    `json:"status"`  // upstream HTTP status; 0 when no answer came
	Outcome       string `json:"outcome"` // "ok", "error", "timeout", or "cooling": every account cooled down or was busy
	Ms            int64  `json:"ms"`
	Error         string `json:"error,omitempty"`
}

// sentHop is the hop of an attempt with result res. The error text is res.msg, which send already
// cleaned of the key.
func sentHop(step int, provider, account, model string, res result, began time.Time) Hop {
	h := Hop{Step: step, Provider: provider, Account: account, UpstreamModel: model, Status: res.status,
		Outcome: "error", Ms: time.Since(began).Milliseconds(), Error: res.msg}
	switch {
	case res.canceled:
		h.Error = "canceled"
	case res.class == upstream.OK:
		h.Status, h.Outcome = http.StatusOK, "ok"
	case res.timeout:
		h.Outcome = "timeout"
	}
	if r := []rune(h.Error); len(r) > maxHopError {
		h.Error = string(r[:maxHopError-1]) + "…"
	}
	return h
}

// addHop appends h to a trail that has fewer than maxHops.
func addHop(trail []Hop, h Hop) []Hop {
	if len(trail) >= maxHops {
		return trail
	}
	return append(trail, h)
}

type stateFile struct {
	Accounts map[string]accountState `json:"accounts"`
	Totals   Totals                  `json:"totals"`
	Log      []LogEntry              `json:"log"`
}

func accountKey(group, name string) string { return group + "/" + name }

// acct returns the runtime state for an account, creating it. Call with s.mu held.
func (s *Server) acct(group, name string) *account {
	k := accountKey(group, name)
	a := s.accounts[k]
	if a == nil {
		a = &account{vt: s.clocks[group]}
		s.accounts[k] = a
	}
	return a
}

// chatGroup is the state group of one upstream chat model. Providers limit chat requests per model
// (Groq does, per organization), so each model has its own cooldown, counters and rotation for an
// account, and a 429 for one model leaves the account usable for the other models and for
// transcriptions. A provider name has no "/", so a state key with two or more "/" is a chat state.
// max_concurrent limits the requests in flight per account and model, because each state counts its own.
func chatGroup(provider, model string) string { return provider + "/" + model }

// chatStates returns the chat states of one account by upstream model. Call with s.mu held.
func (s *Server) chatStates(group, name string) map[string]*account {
	prefix, suffix := group+"/", "/"+name
	out := map[string]*account{}
	for k, a := range s.accounts {
		// The longer length leaves out the transcription key "group/name".
		if len(k) > len(prefix)+len(suffix) && strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) {
			out[k[len(prefix):len(k)-len(suffix)]] = a
		}
	}
	return out
}

// forgetAccount drops the state of an account and its chat states, so that an account added
// later with the same name starts clean. Call with s.mu held.
func (s *Server) forgetAccount(group, name string) {
	delete(s.accounts, accountKey(group, name))
	for model := range s.chatStates(group, name) {
		delete(s.accounts, accountKey(chatGroup(group, model), name))
	}
}

// renameAccount moves the state of an account and its chat states to the new name. Call with s.mu held.
func (s *Server) renameAccount(group, name, newName string) {
	s.accounts[accountKey(group, newName)] = s.acct(group, name)
	delete(s.accounts, accountKey(group, name))
	for model, a := range s.chatStates(group, name) {
		s.accounts[accountKey(chatGroup(group, model), newName)] = a
		delete(s.accounts, accountKey(chatGroup(group, model), name))
	}
}

// clearCooldowns lifts the cooldown, the invalid mark and the failure counts of an account and
// of its chat states. Call with s.mu held.
func (s *Server) clearCooldowns(group, name string) {
	reset := func(a *account) { a.Invalid, a.CooldownUntil, a.RateFails, a.ServerFails = false, time.Time{}, 0, 0 }
	reset(s.acct(group, name))
	for _, a := range s.chatStates(group, name) {
		reset(a)
	}
}

// forgetProvider drops all runtime state, clocks and transports of a provider group, so a provider
// added later with the same name starts clean. Call with s.mu held.
func (s *Server) forgetProvider(group string) {
	prefix := group + "/"
	for k := range s.accounts {
		if strings.HasPrefix(k, prefix) {
			delete(s.accounts, k)
		}
	}
	for k := range s.clocks {
		if k == group || strings.HasPrefix(k, prefix) {
			delete(s.clocks, k)
		}
	}
	for k, tr := range s.transports {
		if k == group || strings.HasPrefix(k, prefix) {
			tr.CloseIdleConnections()
			delete(s.transports, k)
		}
	}
}

// renameProvider moves all runtime state, clocks and transports of a provider group to newGroup.
// Call with s.mu held.
func (s *Server) renameProvider(group, newGroup string) {
	if group == newGroup {
		return
	}
	prefix, newPrefix := group+"/", newGroup+"/"
	for k, v := range s.accounts {
		if rest, ok := strings.CutPrefix(k, prefix); ok {
			s.accounts[newPrefix+rest] = v
			delete(s.accounts, k)
		}
	}
	for k, v := range s.clocks {
		if k == group {
			s.clocks[newGroup] = v
			delete(s.clocks, k)
		} else if rest, ok := strings.CutPrefix(k, prefix); ok {
			s.clocks[newPrefix+rest] = v
			delete(s.clocks, k)
		}
	}
	for k, tr := range s.transports {
		if k == group {
			s.transports[newGroup] = tr
			delete(s.transports, k)
		} else if rest, ok := strings.CutPrefix(k, prefix); ok {
			s.transports[newPrefix+rest] = tr
			delete(s.transports, k)
		}
	}
}

// skips records why accounts were not usable, to pick the final error.
type skips struct {
	soonest  time.Time // earliest cooldown end
	busy     bool
	waited   int // accounts skipped for a cooldown or max_concurrent; a step compares it to tell if it had one
	tooBig   bool
	format   bool
	disabled bool
	// azure-speech targets skipped before any account: a format they cannot
	// take, or a failed conversion
	unsupported bool
	badAudio    bool
}

func (k *skips) cooldown(t time.Time) {
	if k.soonest.IsZero() || t.Before(k.soonest) {
		k.soonest = t
	}
}

// choose returns the usable account with the lowest weighted virtual time;
// with equal weights that is the least recently used one. It changes no
// routing state, so the dashboard preview can share the rule with pick.
// Call with s.mu held.
func (s *Server) choose(group string, p *config.Provider, size int64, needTS bool, tried map[string]bool, sk *skips) (*config.Account, *account, float64) {
	now := s.now()
	clock := s.clocks[group]
	var best *config.Account
	var bestState *account
	bestVT := 0.0
	for _, cfgA := range p.Accounts {
		a := s.acct(group, cfgA.Name)
		switch {
		case !cfgA.Enabled:
			sk.disabled = true
			continue
		case cfgA.MaxFileMB > 0 && size > int64(cfgA.MaxFileMB)<<20:
			sk.tooBig = true
			continue
		case cfgA.PlainJSON && needTS:
			sk.format = true
			continue
		case now.Before(a.CooldownUntil):
			sk.cooldown(a.CooldownUntil)
			sk.waited++
			continue
		case tried[cfgA.Name]:
			continue
		case cfgA.MaxConcurrent > 0 && a.inflight >= cfgA.MaxConcurrent:
			sk.busy = true
			sk.waited++
			continue
		}
		vt := max(a.vt, clock)
		if best == nil || vt < bestVT || (vt == bestVT && a.LastUsed.Before(bestState.LastUsed)) {
			best, bestState, bestVT = cfgA, a, vt
		}
	}
	return best, bestState, bestVT
}

// pick chooses an account with choose and reserves a concurrency slot,
// which release frees.
func (s *Server) pick(group string, p *config.Provider, size int64, needTS bool, tried map[string]bool, sk *skips) *config.Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	best, bestState, bestVT := s.choose(group, p, size, needTS, tried, sk)
	if best == nil {
		return nil
	}
	w := best.Weight
	if w <= 0 {
		w = 1
	}
	s.clocks[group] = bestVT
	bestState.vt = bestVT + 1/float64(w)
	bestState.inflight++
	bestState.LastUsed = s.now()
	bestState.Requests++
	return best
}

// release records an attempt's outcome and frees its concurrency slot.
func (s *Server) release(group, name string, class upstream.Class, retry time.Duration, audio float64, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.acct(group, name)
	a.inflight--
	s.applyOutcome(a, class, retry, audio, msg)
	s.markDirty()
}

// free frees a concurrency slot without judging the account, after a client abort.
func (s *Server) free(group, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acct(group, name).inflight--
}

// applyOutcome updates cooldowns and counters. Call with s.mu held.
func (s *Server) applyOutcome(a *account, class upstream.Class, retry time.Duration, audio float64, msg string) {
	now := s.now()
	if class == upstream.OK {
		a.RateFails, a.ServerFails, a.Invalid = 0, 0, false
		a.CooldownUntil = time.Time{}
		a.AudioSeconds += audio
		a.LastSuccessAt = now
		return
	}
	a.Errors++
	a.LastError, a.LastErrorAt = msg, now
	var d time.Duration
	switch class {
	case upstream.RateLimited:
		a.RateFails++
		d = retry
		if d <= 0 {
			d = backoff(rateBase, a.RateFails, rateCap)
		}
	case upstream.Invalid:
		a.Invalid = true
		d = invalidPenalty
	case upstream.Quota:
		d = time.Duration(s.cfg.Load().QuotaCooldown)
	case upstream.ServerError:
		a.ServerFails++
		d = backoff(serverBase, a.ServerFails, serverCap)
	default:
		return
	}
	a.CooldownUntil = now.Add(d)
}

func backoff(base time.Duration, n int, limit time.Duration) time.Duration {
	d := base
	for i := 1; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// transport returns the shared transport of a connection pool: a provider group for chat, an
// account for transcriptions.
func (s *Server) transport(pool string) *http.Transport {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transports[pool]
	if t == nil {
		timeout := time.Duration(s.cfg.Load().RequestTimeout)
		t = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout, // the upstream sends headers only after it has transcribed
			ExpectContinueTimeout: time.Second,
			// Dictation sends a request every few minutes; a warm connection saves the TLS handshake each time.
			IdleConnTimeout:     15 * time.Minute,
			HTTP2:               &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second},
			MaxIdleConnsPerHost: 16,
			WriteBufferSize:     256 << 10, // the 4 KB default costs a syscall per 4 KB of upload
		}
		s.transports[pool] = t
	}
	return t
}

// recordRequest adds a finished client request to the totals and the log.
func (s *Server) recordRequest(e LogEntry) {
	if e.Attempts == 1 && e.Status == http.StatusOK {
		e.Tried = nil // most requests: the entry already tells the one route
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	day := e.Time.Local().Format(time.DateOnly)
	if s.totals.Day != day {
		s.totals.Day, s.totals.Today, s.totals.ChatToday = day, Counter{}, Counter{}
	}
	counters := []*Counter{&s.totals.Today, &s.totals.All}
	if e.Kind == "chat" {
		counters = append(counters, &s.totals.ChatToday, &s.totals.ChatAll)
	}
	for _, c := range counters {
		c.Requests++
		if e.Status == http.StatusOK {
			c.Success++
		}
		c.AudioSeconds += e.AudioSeconds
		c.LatencyMs += e.LatencyMs
		if e.Attempts > 0 {
			c.Answered++
			c.AnsweredLatencyMs += e.LatencyMs
		}
	}
	size := s.cfg.Load().RequestLogSize
	s.reqLog = append(s.reqLog, e)
	if len(s.reqLog) > size {
		// Copy only when the slice doubles, so trimming stays cheap.
		if len(s.reqLog) >= 2*size {
			s.reqLog = append([]LogEntry(nil), s.reqLog[len(s.reqLog)-size:]...)
		}
	}
	s.markDirty()
}

// logTail returns the newest entries, at most the configured log size.
func (s *Server) logTail() []LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.reqLog
	if size := s.cfg.Load().RequestLogSize; len(l) > size {
		l = l[len(l)-size:]
	}
	return append([]LogEntry(nil), l...)
}

func (s *Server) markDirty() {
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

func (s *Server) persistLoop() {
	defer close(s.done)
	for {
		select {
		case <-s.stop:
			return
		case <-s.dirty:
		}
		select {
		case <-s.stop:
			return
		case <-time.After(saveDebounce):
		}
		if err := s.saveState(); err != nil {
			s.opts.Logger.Printf("save state: %v", err)
		}
	}
}

func (s *Server) loadState() error {
	b, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st stateFile
	if err := json.Unmarshal(b, &st); err != nil {
		return fmt.Errorf("state file %s: %w", s.statePath, err)
	}
	for k, v := range st.Accounts {
		s.accounts[k] = &account{accountState: v}
	}
	s.totals = st.Totals
	s.reqLog = st.Log
	return nil
}

func (s *Server) saveState() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	st := stateFile{Accounts: make(map[string]accountState, len(s.accounts)), Totals: s.totals}
	for k, a := range s.accounts {
		st.Accounts[k] = a.accountState
	}
	l := s.reqLog
	if size := s.cfg.Load().RequestLogSize; len(l) > size {
		l = l[len(l)-size:]
	}
	st.Log = make([]LogEntry, len(l))
	for i, e := range l {
		e.Tried = nil // the trail is for the live dashboard only
		st.Log[i] = e
	}
	b, err := json.Marshal(st)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(s.statePath, b)
}
