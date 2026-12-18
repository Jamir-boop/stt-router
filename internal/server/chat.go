package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Jamir-boop/stt-router/internal/config"
	"github.com/Jamir-boop/stt-router/internal/upstream"
)

const maxChatBody = 1 << 20

// Variables, so that tests can set milliseconds.
var (
	// chatAttemptTimeout limits one attempt, so that a slow step leaves time for the next one. The last
	// target of the chain gets the rest of chatTotalBudget.
	chatAttemptTimeout = 5 * time.Second
	// shortcut: one total budget for every client (under Voxtype's 14 s); add a client-sent budget when a patient client is cut
	chatTotalBudget = 12 * time.Second
)

// handleChat serves POST /v1/chat/completions, which clients use to clean up a transcript. It
// routes like handleTranscribe, over the openai-type and anthropic-type targets of the model. Each
// upstream model has its own account state (see chatGroup). It does not stream.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	deadline := time.Now().Add(chatTotalBudget) // real time, like the attempt timers; s.now can be a test clock
	cfg := s.cfg.Load()
	keyName, ok := s.clientAuth(cfg, r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "missing or invalid client key")
		return
	}
	entry := LogEntry{Time: start, ClientKey: keyName, Kind: "chat"}
	defer func() {
		entry.LatencyMs = s.now().Sub(start).Milliseconds()
		s.recordRequest(entry)
		s.logLine(entry)
	}()
	fail := func(status int, typ, code, msg string) {
		entry.Status, entry.Error = status, msg
		writeError(w, status, typ, code, msg)
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxChatBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "request body is larger than 1 MB")
		} else {
			fail(http.StatusBadRequest, "invalid_request_error", "invalid_request", "read body: "+err.Error())
		}
		return
	}
	entry.UploadBytes = int64(len(raw))
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_request", "body must be a JSON object")
		return
	}
	var model string
	if err := json.Unmarshal(body["model"], &model); err != nil || model == "" {
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_request", "model is required and must be a string")
		return
	}
	chain, ok := cfg.Models[model]
	if !ok {
		// The name is not logged or echoed in full: it can be as long as the body.
		fail(http.StatusNotFound, "invalid_request_error", "model_not_found", fmt.Sprintf("model %.100q is not served by this router", model))
		return
	}
	entry.Model = model
	if string(body["stream"]) == "true" {
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_request", "stream is not supported")
		return
	}
	var targets []config.Target // only openai-type and anthropic-type providers have chat completions
	for _, t := range chain {
		if typ := cfg.Providers[t.Provider].Type; typ == config.TypeOpenAI || typ == config.TypeAnthropic {
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_request",
			fmt.Sprintf("model %q has no openai-type or anthropic-type target, so it cannot serve chat completions", model))
		return
	}

	var sk skips
	var refused *result // the last 4xx of an upstream: it refused this request
	lastErr := ""
targets:
	for i, t := range targets {
		p := cfg.Providers[t.Provider]
		build := upstream.ChatBody
		if p.Type == config.TypeAnthropic {
			build = upstream.AnthropicBody
		}
		upstreamBody, err := build(body, t.Model, t.Params)
		var re *upstream.RequestError
		if errors.As(err, &re) {
			// This target cannot take the request, but another provider may.
			refused = &result{class: upstream.ClientError, status: http.StatusBadRequest, msg: re.Msg}
			continue
		}
		if err != nil {
			fail(http.StatusInternalServerError, "server_error", "invalid_params", fmt.Sprintf("%s/%s: %v", t.Provider, t.Model, err))
			return
		}
		group := chatGroup(t.Provider, t.Model)
		tried := map[string]bool{}
		waited := sk.waited
		for {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				break targets
			}
			timeout := remaining
			if i < len(targets)-1 {
				timeout = min(chatAttemptTimeout, remaining)
			}
			acc := s.pick(group, p, 0, false, tried, &sk)
			if acc == nil {
				if len(tried) == 0 && sk.waited > waited {
					entry.Tried = addHop(entry.Tried, Hop{Step: i + 1, Provider: t.Provider, UpstreamModel: t.Model, Outcome: "cooling"})
				}
				break
			}
			tried[acc.Name] = true
			entry.Attempts++
			entry.Provider, entry.Account, entry.UpstreamModel = t.Provider, acc.Name, t.Model
			began := time.Now()
			res := s.chatAttempt(r.Context(), timeout, t.Provider, p, acc, upstreamBody)
			entry.Tried = addHop(entry.Tried, sentHop(i+1, t.Provider, acc.Name, t.Model, res, began))
			if res.canceled {
				s.free(group, acc.Name)
				entry.Status, entry.Error = 499, "client closed the request"
				return
			}
			s.release(group, acc.Name, res.class, res.retry, 0, res.msg)
			if res.class == upstream.OK {
				entry.Status = http.StatusOK
				if res.contentType != "" {
					w.Header().Set("Content-Type", res.contentType)
				}
				w.WriteHeader(http.StatusOK)
				w.Write(res.body)
				return
			}
			lastErr = fmt.Sprintf("%s/%s: %s", t.Provider, acc.Name, res.msg)
			if res.class == upstream.ClientError {
				// The other accounts of this target would refuse it too, but another provider may take it.
				refused = &res
				break
			}
		}
	}

	if refused != nil {
		entry.Status, entry.Error = refused.status, refused.msg
		writeUpstreamError(w, refused.status, refused.body, refused.msg)
		return
	}
	if time.Until(deadline) <= 0 {
		// The budget ends before the client gives up, so the client sees the cause, not a dropped connection.
		fail(http.StatusGatewayTimeout, "server_error", "timeout",
			fmt.Sprintf("model %q did not answer within %s; last error: %s", model, chatTotalBudget, cmp.Or(lastErr, "none")))
		return
	}
	s.failExhausted(w, fail, &sk, model, "", lastErr)
}

// chatAttempt sends one chat completion to one account. The result of an anthropic-type account
// is translated to an OpenAI chat.completion body. A timeout is a ServerError, not a cancel: send
// checks only ctx, the client's context.
func (s *Server) chatAttempt(ctx context.Context, timeout time.Duration, provider string, p *config.Provider, acc *config.Account, body []byte) result {
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	apiKey := config.Resolve(acc.APIKey)
	userAgent := "stt-router/" + s.opts.Version
	var hreq *http.Request
	var err error
	if p.Type == config.TypeAnthropic {
		hreq, err = upstream.NewAnthropicRequest(actx, p.BaseURL+"/v1/messages", apiKey, userAgent, body)
	} else {
		hreq, err = upstream.NewChatRequest(actx, p.BaseURL, apiKey, userAgent, body)
	}
	if err != nil {
		return result{class: upstream.ServerError, msg: err.Error()}
	}
	res := s.send(ctx, provider, p, apiKey, hreq)
	if p.Type == config.TypeAnthropic && res.class == upstream.OK && !res.canceled {
		out, err := upstream.ChatFromAnthropic(res.body, s.now())
		switch {
		case errors.Is(err, upstream.ErrRefused):
			// Like a 4xx: the other accounts of this target would refuse too, the next target may answer.
			return result{class: upstream.ClientError, status: http.StatusBadRequest, msg: err.Error()}
		case err != nil:
			return result{class: upstream.ServerError, msg: err.Error()}
		}
		return result{class: upstream.OK, body: out, contentType: "application/json"}
	}
	// A 200 that is not JSON (a proxy page, a cut body) would break the client, so another account gets the request.
	if res.class == upstream.OK && !res.canceled && !json.Valid(res.body) {
		return result{class: upstream.ServerError, msg: "upstream returned invalid JSON"}
	}
	return res
}
