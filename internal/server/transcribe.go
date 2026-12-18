package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Jamir-boop/stt-router/internal/config"
	"github.com/Jamir-boop/stt-router/internal/spool"
	"github.com/Jamir-boop/stt-router/internal/transcript"
	"github.com/Jamir-boop/stt-router/internal/upstream"
)

const (
	formOverhead  = 1 << 20 // room for the non-file form fields
	maxFieldBytes = 64 << 10
	maxFields     = 200
	maxErrorBody  = 1 << 20
	maxResultBody = 64 << 20
)

var readerPool = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 64<<10) }}

type clientForm struct {
	model, format string
	words         bool
	req           upstream.Request
	file          *spool.Spool
}

type formError struct {
	status int
	param  string
	msg    string
}

func (e *formError) Error() string { return e.msg }

func (s *Server) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	cfg := s.cfg.Load()
	keyName, ok := s.clientAuth(cfg, r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "missing or invalid client key")
		return
	}
	entry := LogEntry{Time: start, ClientKey: keyName}
	defer func() {
		entry.LatencyMs = s.now().Sub(start).Milliseconds()
		s.recordRequest(entry)
		s.logLine(entry)
	}()
	fail := func(status int, typ, code, msg string) {
		entry.Status, entry.Error = status, msg
		writeError(w, status, typ, code, msg)
	}

	maxBytes := int64(cfg.MaxUploadMB) << 20
	if r.ContentLength > maxBytes+formOverhead {
		fail(http.StatusRequestEntityTooLarge, "invalid_request_error", "file_too_large",
			fmt.Sprintf("upload is larger than max_upload_mb (%d MB)", cfg.MaxUploadMB))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+formOverhead)
	form, err := s.readForm(r, cfg, maxBytes)
	if form != nil && form.file != nil {
		defer form.file.Close() // also runs when the client aborts
	}
	if err != nil {
		var fe *formError
		if !errors.As(err, &fe) {
			fe = &formError{status: http.StatusBadRequest, msg: err.Error()}
		}
		code := "invalid_request"
		if fe.status == http.StatusRequestEntityTooLarge {
			code = "file_too_large"
		}
		entry.Error = fe.msg
		entry.Status = fe.status
		var e apiError
		e.Error.Message, e.Error.Type, e.Error.Code = fe.msg, "invalid_request_error", code
		if fe.param != "" {
			e.Error.Param = &fe.param
		}
		writeJSON(w, fe.status, e)
		return
	}
	entry.Model = form.model
	entry.UploadBytes = form.file.Size()

	chain, ok := cfg.Models[form.model]
	if !ok {
		fail(http.StatusNotFound, "invalid_request_error", "model_not_found", fmt.Sprintf("model %q is not served by this router", form.model))
		return
	}
	var targets []config.Target // anthropic-type providers serve chat completions only
	for _, t := range chain {
		if cfg.Providers[t.Provider].Type != config.TypeAnthropic {
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_request",
			fmt.Sprintf("model %q has only anthropic-type targets, so it cannot serve transcriptions", form.model))
		return
	}

	needTS := transcript.NeedsTimestamps(form.format)
	// shortcut: only PCM WAV is split; split large compressed uploads (with ffmpeg) when a client sends them.
	wav, isWAV := parseWAV(form.file, form.file.Size())
	var cuts []int64
	if limit := splitLimit(cfg, targets); isWAV && limit > 0 && form.file.Size() > limit {
		if cuts, err = cutPoints(form.file, wav, limit); err != nil {
			fail(http.StatusInternalServerError, "server_error", "internal_error", "read upload: "+err.Error())
			return
		}
	}
	var prog *progress
	if loopbackPeer(r) { // the desktop; never a LAN client or a realtime turn
		audio := 0.0
		if isWAV {
			audio = wav.seconds(wav.dataLen)
		}
		prog = s.startProgress(max(len(cuts)-1, 1), audio)
	}
	// done ends the request; the progress file gets the final state from the log entry.
	done := func() { prog.finish(entry.Status == http.StatusOK, entry.Error) }

	if cuts == nil {
		rf := s.routeFile(r.Context(), cfg, targets, &form.req, needTS, prog)
		entry.Attempts, entry.Provider, entry.Account, entry.UpstreamModel = rf.attempts, rf.provider, rf.account, rf.upstreamModel
		entry.Tried = rf.hops
		if rf.tr != nil {
			prog.partDone()
			entry.AudioSeconds = rf.tr.Duration
			writeTranscript(w, &entry, rf.tr, form.format)
		} else {
			s.failRouted(w, r, fail, &entry, &rf, form.model, form.format)
		}
		done()
		return
	}

	results, failed := s.routeParts(r.Context(), cfg, targets, form, wav, cuts, needTS, prog)
	var last routed // the failed part, else the last part that was sent
	for _, rf := range results {
		entry.Attempts += rf.attempts
		for _, h := range rf.hops { // in part order
			entry.Tried = addHop(entry.Tried, h)
		}
		if rf.attempts > 0 {
			last = rf
		}
	}
	if failed >= 0 {
		last = results[failed]
	}
	entry.Provider, entry.Account, entry.UpstreamModel = last.provider, last.account, last.upstreamModel
	if failed < 0 && r.Context().Err() == nil {
		trs := make([]*transcript.Transcript, len(results))
		offsets := make([]float64, len(results))
		for i := range results {
			trs[i], offsets[i] = results[i].tr, wav.seconds(cuts[i])
		}
		tr := transcript.Join(trs, offsets)
		entry.AudioSeconds = tr.Duration
		writeTranscript(w, &entry, tr, form.format)
	} else {
		s.failRouted(w, r, fail, &entry, &last, form.model, form.format)
		if failed >= 0 {
			entry.Error = fmt.Sprintf("part %d of %d: %s", failed+1, len(results), entry.Error)
		}
	}
	done()
}

// routeParts routes the parts of a split WAV in parallel. Each part is a WAV of its own: a new
// header and a range of the spooled data. Each goes through the same routing as a whole upload,
// with the client's fields, prompt included. It returns the result of each part and the index of
// the part that failed, or -1. A failed part cancels the others.
func (s *Server) routeParts(ctx context.Context, cfg *config.Config, targets []config.Target, form *clientForm, wav wavInfo, cuts []int64, needTS bool, prog *progress) ([]routed, int) {
	parts := len(cuts) - 1
	// shortcut: one worker per enabled account of the first target keeps the parts on that
	// provider; count only the accounts that can take a part if the limits ever differ a lot.
	workers := 0
	for _, a := range cfg.Providers[targets[0].Provider].Accounts {
		if a.Enabled {
			workers++
		}
	}
	workers = max(min(workers, parts), 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]routed, parts)
	failed := -1
	var failOnce sync.Once
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					continue // a part failed or the client left
				}
				off, n := wav.dataOff+cuts[i], cuts[i+1]-cuts[i]
				// A part with no speech gets no request; it still counts for the times and the duration.
				if speech, err := hasSpeech(form.file.Section(off, n), wav); err == nil && !speech {
					results[i] = routed{tr: &transcript.Transcript{Duration: wav.seconds(n)}}
					prog.partDone()
					continue
				}
				head := wavHeader(wav.rate, wav.channels, n)
				req := form.req
				req.File = upstream.File{Name: form.req.File.Name, ContentType: form.req.File.ContentType, Size: wavHeaderSize + n,
					Open: func() io.Reader { return io.MultiReader(bytes.NewReader(head), form.file.Section(off, n)) }}
				results[i] = s.routeFile(ctx, cfg, targets, &req, needTS, prog)
				switch {
				case results[i].tr != nil:
					prog.partDone()
				case !results[i].canceled:
					failOnce.Do(func() { failed = i; cancel() })
				}
			}
		}()
	}
feed:
	for i := range parts {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	return results, failed
}

// routed is the outcome of routing one file over the targets of a model.
type routed struct {
	tr                               *transcript.Transcript
	attempts                         int
	provider, account, upstreamModel string // of the last attempt
	canceled                         bool
	refused                          *result // an upstream refused the request: a 4xx other than 413
	sk                               skips
	lastErr                          string
	hops                             []Hop
}

// routeFile sends one file to the targets in order, and to the accounts of each target, until one
// succeeds. A nil prog writes no progress.
func (s *Server) routeFile(ctx context.Context, cfg *config.Config, targets []config.Target, req *upstream.Request, needTS bool, prog *progress) routed {
	var out routed
	var prep audioPrep
	defer prep.close()
	for i, t := range targets {
		p := cfg.Providers[t.Provider]
		rq := req
		if p.Type == config.TypeAzureSpeech {
			file, err := s.azureFile(ctx, cfg, p, req, &prep)
			if ctx.Err() != nil {
				out.canceled = true
				return out
			}
			if err != nil {
				// The target cannot take this audio; no account is judged.
				if errors.Is(err, errUnsupported) {
					out.sk.unsupported = true
				} else {
					out.sk.badAudio = true
				}
				out.lastErr = fmt.Sprintf("%s: %v", t.Provider, err)
				continue
			}
			c := *req
			c.File = file
			rq = &c
		}
		tried := map[string]bool{}
		waited := out.sk.waited
		for {
			acc := s.pick(t.Provider, p, rq.File.Size, needTS, tried, &out.sk)
			if acc == nil {
				if len(tried) == 0 && out.sk.waited > waited {
					out.hops = addHop(out.hops, Hop{Step: i + 1, Provider: t.Provider, UpstreamModel: t.Model, Outcome: "cooling"})
				}
				break
			}
			tried[acc.Name] = true
			out.attempts++
			out.provider, out.account, out.upstreamModel = t.Provider, acc.Name, t.Model
			began := time.Now()
			res := s.attempt(ctx, cfg, t.Provider, p, acc, t.Model, rq)
			out.hops = addHop(out.hops, sentHop(i+1, t.Provider, acc.Name, t.Model, res, began))
			if res.canceled {
				s.free(t.Provider, acc.Name)
				out.canceled = true
				return out
			}
			audio := 0.0
			if res.tr != nil {
				audio = res.tr.Duration
			}
			s.release(t.Provider, acc.Name, res.class, res.retry, audio, res.msg)
			if res.class == upstream.OK {
				out.tr = res.tr
				return out
			}
			if res.class == upstream.ClientError {
				if res.status != http.StatusRequestEntityTooLarge {
					out.refused = &res
					return out
				}
				// Too big for this account, like a max_file_mb skip: another account or target may take it.
				out.sk.tooBig = true
			}
			out.lastErr = fmt.Sprintf("%s/%s: %s", t.Provider, acc.Name, res.msg)
			prog.retrying()
		}
	}
	return out
}

func writeTranscript(w http.ResponseWriter, entry *LogEntry, tr *transcript.Transcript, format string) {
	entry.Status = http.StatusOK
	body, ct := tr.Render(format)
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// failRouted answers a request whose routing did not succeed.
func (s *Server) failRouted(w http.ResponseWriter, r *http.Request, fail func(status int, typ, code, msg string), entry *LogEntry, rf *routed, model, format string) {
	switch {
	case r.Context().Err() != nil || rf.canceled:
		entry.Status, entry.Error = 499, "client closed the request"
	case rf.refused != nil:
		entry.Status, entry.Error = rf.refused.status, rf.refused.msg
		writeUpstreamError(w, rf.refused.status, rf.refused.body, rf.refused.msg)
	default:
		s.failExhausted(w, fail, &rf.sk, model, format, rf.lastErr)
	}
}

// failExhausted ends a request that no target could serve. format is the response_format of a
// transcription, and empty for a chat completion.
func (s *Server) failExhausted(w http.ResponseWriter, fail func(status int, typ, code, msg string), sk *skips, model, format, lastErr string) {
	suffix := ""
	if lastErr != "" {
		suffix = "; last error: " + lastErr
	}
	switch {
	case !sk.soonest.IsZero() || sk.busy:
		wait := time.Second
		if !sk.soonest.IsZero() {
			wait = max(sk.soonest.Sub(s.now()), time.Second)
		}
		secs := int64(math.Ceil(wait.Seconds()))
		w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
		fail(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded",
			fmt.Sprintf("all accounts for model %q are cooling down or busy; retry in %d s%s", model, secs, suffix))
	case sk.tooBig:
		fail(http.StatusRequestEntityTooLarge, "invalid_request_error", "file_too_large",
			fmt.Sprintf("upload is larger than max_file_mb of every account for model %q%s", model, suffix))
	case sk.format:
		fail(http.StatusBadRequest, "invalid_request_error", "unsupported_response_format",
			fmt.Sprintf("response_format %q needs timestamps, and every account for model %q has plain_json set%s", format, model, suffix))
	case sk.unsupported:
		fail(http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported_media_type",
			fmt.Sprintf("no target of model %q can take this audio format: azure-speech takes WAV, MP3 or FLAC%s", model, suffix))
	case sk.badAudio:
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_audio",
			fmt.Sprintf("the audio could not be converted for model %q%s", model, suffix))
	default:
		fail(http.StatusServiceUnavailable, "server_error", "no_account",
			fmt.Sprintf("no enabled account for model %q%s", model, suffix))
	}
}

func writeUpstreamError(w http.ResponseWriter, status int, body []byte, msg string) {
	var probe struct {
		Error map[string]any `json:"error"`
	}
	if json.Unmarshal(body, &probe) == nil && probe.Error != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
		return
	}
	writeError(w, status, "invalid_request_error", "upstream_error", msg)
}

// readForm parses the multipart form as a stream and spools the file.
func (s *Server) readForm(r *http.Request, cfg *config.Config, maxBytes int64) (f *clientForm, err error) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return nil, &formError{status: http.StatusBadRequest, msg: "body must be multipart/form-data with a boundary"}
	}
	// multipart.NewReader reuses a big enough *bufio.Reader, so the socket is
	// read in large chunks instead of its default 4 KB.
	br := readerPool.Get().(*bufio.Reader)
	br.Reset(r.Body)
	defer func() { br.Reset(nil); readerPool.Put(br) }()
	mr := multipart.NewReader(br, params["boundary"])
	f = &clientForm{format: transcript.FormatJSON}
	tooLarge := func(err error) error {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) || errors.Is(err, spool.ErrTooLarge) {
			return &formError{status: http.StatusRequestEntityTooLarge, param: "file",
				msg: fmt.Sprintf("upload is larger than max_upload_mb (%d MB)", cfg.MaxUploadMB)}
		}
		return &formError{status: http.StatusBadRequest, msg: "read form: " + err.Error()}
	}
	nfields := 0
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return f, tooLarge(err)
		}
		name := part.FormName()
		if name == "file" {
			if f.file != nil {
				return f, &formError{status: http.StatusBadRequest, param: "file", msg: "only one file is allowed"}
			}
			sp, err := spool.New(part, r.ContentLength, int64(cfg.SpoolMemoryMB)<<20, maxBytes, s.opts.TempDir)
			if err != nil {
				return f, tooLarge(err)
			}
			f.file = sp
			f.req.File = upstream.File{Name: part.FileName(), ContentType: part.Header.Get("Content-Type"), Size: sp.Size(), Open: sp.Open}
			continue
		}
		if name == "" {
			continue
		}
		if nfields++; nfields > maxFields {
			return f, &formError{status: http.StatusBadRequest, msg: "too many form fields"}
		}
		b, err := io.ReadAll(io.LimitReader(part, maxFieldBytes+1))
		if err != nil {
			return f, tooLarge(err)
		}
		if len(b) > maxFieldBytes {
			return f, &formError{status: http.StatusBadRequest, param: name, msg: "form field " + name + " is too long"}
		}
		v := string(b)
		switch name {
		case "model":
			f.model = v
		case "language":
			f.req.Language = v
		case "prompt":
			f.req.Prompt = v
		case "temperature":
			if _, err := strconv.ParseFloat(v, 64); err != nil {
				return f, &formError{status: http.StatusBadRequest, param: name, msg: "temperature must be a number"}
			}
			f.req.Temperature = v
		case "response_format":
			if !transcript.ValidFormat(v) {
				return f, &formError{status: http.StatusBadRequest, param: name,
					msg: fmt.Sprintf("response_format %q is not supported; use json, text, verbose_json, srt or vtt", v)}
			}
			f.format = v
		case "timestamp_granularities[]", "timestamp_granularities":
			switch v {
			case "word":
				f.words = true
			case "segment":
			default:
				return f, &formError{status: http.StatusBadRequest, param: name, msg: "timestamp_granularities must be segment or word"}
			}
		default:
			f.req.Extra = append(f.req.Extra, upstream.Field{Name: name, Value: v})
		}
	}
	if f.file == nil {
		return f, &formError{status: http.StatusBadRequest, param: "file", msg: "file is required"}
	}
	if f.model == "" {
		return f, &formError{status: http.StatusBadRequest, param: "model", msg: "model is required"}
	}
	f.req.Words = f.words
	f.req.Timestamps = transcript.NeedsTimestamps(f.format)
	return f, nil
}

type result struct {
	class       upstream.Class
	retry       time.Duration
	status      int
	body        []byte
	contentType string // of the body of a successful response
	msg         string
	tr          *transcript.Transcript
	canceled    bool
	timeout     bool // the attempt ran out of time
}

// attempt sends one request to one account.
func (s *Server) attempt(ctx context.Context, cfg *config.Config, group string, p *config.Provider, acc *config.Account, model string, base *upstream.Request) result {
	req := *base
	req.Model = model
	req.Plain = acc.PlainJSON
	actx, cancel := context.WithTimeout(ctx, time.Duration(cfg.RequestTimeout))
	defer cancel()
	apiKey := config.Resolve(acc.APIKey)
	hreq, err := upstream.NewHTTPRequest(actx, p.Type, p.BaseURL, apiKey, "stt-router/"+s.opts.Version, &req)
	if err != nil {
		var re *upstream.RequestError
		if errors.As(err, &re) {
			return result{class: upstream.ClientError, status: http.StatusBadRequest, msg: re.Msg}
		}
		return result{class: upstream.ServerError, msg: err.Error()}
	}
	// Each account has its own connections, so parallel parts on two accounts never share one
	// HTTP/2 connection that a stall would fail at once.
	res := s.send(ctx, accountKey(group, acc.Name), p, apiKey, hreq)
	if res.canceled || res.class != upstream.OK {
		return res
	}
	tr, err := upstream.Parse(p.Type, res.body)
	if err != nil {
		return result{class: upstream.ServerError, msg: err.Error()}
	}
	return result{class: upstream.OK, tr: tr}
}

// send runs an upstream request through the transport named pool and sorts the answer.
// ctx is the context of the client request, to tell a client abort from a timeout. A successful
// result has the response body and its content type.
func (s *Server) send(ctx context.Context, pool string, p *config.Provider, apiKey string, hreq *http.Request) result {
	resp, err := (&http.Client{Transport: s.transport(pool)}).Do(hreq)
	if err != nil {
		if ctx.Err() != nil {
			return result{canceled: true}
		}
		msg, timeout := "network error: "+err.Error(), upstream.IsTimeout(err)
		if timeout {
			msg = "upstream timeout: " + err.Error()
		}
		return result{class: upstream.ServerError, msg: msg, timeout: timeout}
	}
	defer resp.Body.Close()
	limit := int64(maxErrorBody)
	if resp.StatusCode/100 == 2 {
		limit = maxResultBody
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		if ctx.Err() != nil {
			return result{canceled: true}
		}
		return result{class: upstream.ServerError, msg: "read upstream response: " + err.Error(), timeout: upstream.IsTimeout(err)}
	}
	class, retry := upstream.Classify(p.Type, resp.StatusCode, resp.Header, body, s.now())
	if class != upstream.OK {
		// Some providers echo the key in their error text; it must not reach the client or the dashboard.
		if apiKey != "" {
			body = bytes.ReplaceAll(body, []byte(apiKey), []byte(MaskKey(apiKey)))
		}
		return result{class: class, retry: retry, status: resp.StatusCode, body: body,
			msg: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, upstream.ErrorMessage(resp.StatusCode, body))}
	}
	return result{class: upstream.OK, body: body, contentType: resp.Header.Get("Content-Type")}
}
