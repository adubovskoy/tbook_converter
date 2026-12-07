package translate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// OpenRouter Batch API transport.
//
// A ":batch" model variant (google/gemini-3.8-flash:batch) is the same model at
// about half the price, served ONLY by POST {base}/batches: the synchronous
// endpoint answers 404 for it. A batch is stored, validated, run in the
// background and fetched whole — minutes at best, up to 24 h on most providers
// and 96 h on Google Vertex.
//
// The pipeline does not know any of this. Every pass still calls Client.chat
// once per request; a batch client parks those calls, submits everything that
// arrived within one quiet window as a single batch, polls it to a final state
// and hands each call its own reply by custom_id. So a phase costs one round
// trip (plus one per retry wave) however many requests it has — which is why
// Client.Workers lifts the concurrency limit.
//
// Batch ids are journaled next to the cache. A request is identified by what it
// asks (batchRequestID), so a re-run after Ctrl-C, a crash or a reboot finds
// its requests in the journal and waits for the batch already paid for instead
// of submitting it again.

const batchSuffix = ":batch"

// IsBatchModel reports whether model is an OpenRouter batch variant.
func IsBatchModel(model string) bool { return strings.HasSuffix(model, batchSuffix) }

// BaseModel drops the ":batch" variant suffix. Cache keys use the base id: the
// variant picks a transport and a price, not other weights, so a book started
// in batch mode can be finished synchronously (and the other way round) without
// re-translating anything.
func BaseModel(model string) string { return strings.TrimSuffix(model, batchSuffix) }

const (
	batchEndpoint = "/v1/chat/completions"
	// Flush early past these; the API's own caps (200 MB, an unpublished
	// request count) answer 413, which submit halves and retries.
	batchMaxRequests = 5000
	batchMaxBytes    = 64 << 20
	// OpenRouter deletes a batch 30 days after submission; a journal record
	// older than that can never be answered.
	batchRetention = 30 * 24 * time.Hour
	// A fresh batch is not readable at once: GET /batches/{id} answers 404 for
	// several seconds after the POST that created it. Inside this window a 404
	// means "not visible yet", not "gone".
	batchVisibilityGrace = 2 * time.Minute

	defaultBatchWindow = 2 * time.Second
	// The first poll is early on purpose: a batch that fails validation (the
	// reasoning switch, an unsupported parameter) does so within seconds.
	defaultBatchPoll = 3 * time.Second
	batchPollGrowth  = 20 // poll delay doubles up to BatchPoll × this (60 s)
)

// BatchEvent is one step in a batch's life, for the caller to show: Status is
// "submitted", "resumed" (found in the journal of an earlier run) or the API's
// own status (validating, in_progress, finalizing, completed, failed, expired,
// cancelled).
type BatchEvent struct {
	ID        string
	Phase     string // the pass waiting on it: glossary, translate, align, judge, …
	Status    string
	Requests  int
	Completed int
	Failed    int
	Provider  string
	ExpiresAt time.Time // zero when the provider documents no hard expiry
	Cost      float64   // charged so far; set once the batch has finished
	Message   string    // the API's error message, if any
}

func (e BatchEvent) String() string {
	s := fmt.Sprintf("batch %s: %s", e.ID, e.Status)
	switch e.Status {
	case "submitted", "resumed":
		s += fmt.Sprintf(", %d request(s)", e.Requests)
		if e.Provider != "" {
			s += " on " + e.Provider
		}
		if !e.ExpiresAt.IsZero() {
			s += ", due by " + e.ExpiresAt.Local().Format("Jan 2 15:04")
		}
	default:
		s += fmt.Sprintf(", %d/%d done", e.Completed, e.Requests)
		if e.Failed > 0 {
			s += fmt.Sprintf(", %d failed", e.Failed)
		}
		if e.Cost > 0 {
			s += fmt.Sprintf(", $%.4f", e.Cost)
		}
	}
	if e.Message != "" {
		s += " — " + e.Message
	}
	return s
}

// batchRequestID is a request's custom_id: a digest of what it asks — model,
// messages and the retry tag — and nothing about how it is sent. A resumed run
// rebuilds the same id before it knows which reasoning shape the endpoint
// wants, and a retry (which changes the tag) never matches the reply it is
// retrying.
func batchRequestID(r *chatRequest) string {
	h := sha256.New()
	io.WriteString(h, BaseModel(r.Model))
	for _, m := range r.Messages {
		h.Write([]byte{0})
		io.WriteString(h, m.Role)
		h.Write([]byte{0})
		io.WriteString(h, m.Content)
	}
	h.Write([]byte{0})
	io.WriteString(h, r.User)
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// batchShape is everything in a request that is NOT what it asks: sampling,
// response format, reasoning. One batch takes one configuration — a mixed one
// is refused whole ("Split the requests into one batch per configuration") —
// so a window's requests are grouped by shape before they are submitted.
func batchShape(r *chatRequest) string {
	cfg := *r
	cfg.Messages, cfg.User = nil, ""
	b, _ := json.Marshal(cfg)
	return string(b)
}

type batchSubmit struct {
	Endpoint string         `json:"endpoint"`
	Model    string         `json:"model"`
	Provider *batchProvider `json:"provider,omitempty"`
	// The API rejects a body whose "requests" is not the LAST field.
	Requests []batchItem `json:"requests"`
}

// batchProvider is the batch-level routing object. Only "only" and
// "allow_fallbacks" exist here; "order" and "sort" are rejected.
type batchProvider struct {
	Only []string `json:"only,omitempty"`
}

type batchItem struct {
	CustomID string          `json:"custom_id"`
	Body     json.RawMessage `json:"body"`
}

type batchObject struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Provider  string `json:"provider"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt *int64 `json:"expires_at"`
	Counts    struct {
		Total     int `json:"total"`
		Completed int `json:"completed"`
		Failed    int `json:"failed"`
	} `json:"request_counts"`
	Usage *struct {
		TotalTokens int      `json:"total_tokens"`
		Cost        *float64 `json:"cost"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Results []batchResult `json:"results"`
}

type batchResult struct {
	CustomID string `json:"custom_id"`
	Response *struct {
		StatusCode int             `json:"status_code"`
		Body       json.RawMessage `json:"body"`
	} `json:"response"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func batchFinal(status string) bool {
	switch status {
	case "completed", "failed", "expired", "cancelled":
		return true
	}
	return false
}

// batchRecord is the journal entry of one submitted batch.
type batchRecord struct {
	ID       string   `json:"id"`
	Model    string   `json:"model"`
	Created  int64    `json:"created_at"`
	Requests []string `json:"requests"` // custom ids
}

type batchWaiter struct {
	ctx   context.Context
	phase string
	id    string
	shape string
	body  []byte
	ch    chan batchReply // buffered: a delivery never blocks on a caller that left
}

type batchReply struct {
	status   int
	body     []byte
	provider string
	// tokenCost is the batch's charge per token. Results carry token counts
	// but no cost — only the batch as a whole is priced — so a request's stats
	// record gets its share by tokens: approximate per request, exact in sum.
	tokenCost float64
	err       error
}

// batchWatch is one batch being polled, and the calls waiting on it.
type batchWatch struct {
	id      string
	created time.Time
	phase   string // of the first call that waited on it; set before the watch starts
	ids     []string
	waiters map[string][]*batchWaiter // by custom id; guarded by batcher.mu
	polling bool                      // guarded by batcher.mu
}

type batcher struct {
	c *Client

	mu         sync.Mutex
	queue      []*batchWaiter
	queueBytes int
	timer      *time.Timer
	loaded     bool
	inflight   map[string]*batchWatch // custom id → the batch that answers it
}

func newBatcher(c *Client) *batcher {
	b := &batcher{c: c, inflight: map[string]*batchWatch{}}
	if _, err := os.Stat(b.reasoningMark()); err == nil {
		c.mandatesReasoning.Store(true)
	}
	return b
}

// reasoningMark is a file remembering that this model rejected the
// reasoning-off switch. The latch in Client is per process; without the file
// every run (and every pass with its own client) would open with a batch that
// is submitted only to be refused.
func (b *batcher) reasoningMark() string {
	if b.c.opts.BatchDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(BaseModel(b.c.opts.Model)))
	return filepath.Join(b.c.opts.BatchDir, "reasoning-"+hex.EncodeToString(sum[:6]))
}

func (b *batcher) noteReasoningMandatory() {
	if p := b.reasoningMark(); p != "" && os.MkdirAll(b.c.opts.BatchDir, 0o755) == nil {
		_ = os.WriteFile(p, []byte(BaseModel(b.c.opts.Model)+"\n"), 0o644)
	}
}

func (b *batcher) window() time.Duration {
	if b.c.opts.BatchWindow > 0 {
		return b.c.opts.BatchWindow
	}
	return defaultBatchWindow
}

func (b *batcher) pollBase() time.Duration {
	if b.c.opts.BatchPoll > 0 {
		return b.c.opts.BatchPoll
	}
	return defaultBatchPoll
}

func (b *batcher) emit(e BatchEvent) {
	if b.c.opts.OnBatch != nil {
		b.c.opts.OnBatch(e)
	}
}

// do is the batch counterpart of Client.once: it queues one request and blocks
// until its batch has answered (or ctx ends — the batch itself lives on and
// the journal lets the next run pick it up).
func (b *batcher) do(ctx context.Context, r *chatRequest, payload []byte, rec *statRec) (string, time.Duration, error) {
	w := &batchWaiter{ctx: ctx, phase: phaseOf(ctx), id: batchRequestID(r), shape: batchShape(r),
		body: payload, ch: make(chan batchReply, 1)}
	b.mu.Lock()
	b.queue = append(b.queue, w)
	b.queueBytes += len(payload)
	if len(b.queue) >= batchMaxRequests || b.queueBytes >= batchMaxBytes {
		b.flushLocked()
	} else if b.timer == nil {
		b.timer = time.AfterFunc(b.window(), b.flush)
	} else {
		b.timer.Reset(b.window())
	}
	b.mu.Unlock()

	select {
	case r := <-w.ch:
		if r.err != nil {
			return "", 0, r.err
		}
		content, ra, err := b.c.decodeChat(r.status, "", r.body, rec)
		if r.provider != "" && (rec.Provider == "" || rec.Provider == b.c.providerLabel()) {
			rec.Provider = r.provider
		}
		if rec.Cost == 0 {
			rec.Cost = r.tokenCost * float64(rec.PromptTok+rec.OutputTok)
		}
		return content, ra, err
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}
}

func (b *batcher) flush() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.flushLocked()
}

func (b *batcher) flushLocked() {
	ws := b.queue
	b.queue, b.queueBytes = nil, 0
	if len(ws) > 0 {
		go b.dispatch(ws)
	}
}

// dispatch routes one window's requests: those a journaled batch already
// carries wait on that batch, the rest go out as a new one.
func (b *batcher) dispatch(ws []*batchWaiter) {
	b.mu.Lock()
	b.loadJournalLocked()
	var shapes []string                  // distinct configurations, in arrival order
	fresh := map[string][]*batchWaiter{} // shape → one waiter per distinct id
	freshWaiters := map[string][]*batchWaiter{}
	var resume []*batchWatch
	for _, w := range ws {
		if w.ctx.Err() != nil {
			continue
		}
		if bw := b.inflight[w.id]; bw != nil {
			bw.waiters[w.id] = append(bw.waiters[w.id], w)
			if !bw.polling {
				bw.polling, bw.phase = true, w.phase
				resume = append(resume, bw)
			}
			continue
		}
		if _, dup := freshWaiters[w.id]; !dup {
			if _, seen := fresh[w.shape]; !seen {
				shapes = append(shapes, w.shape)
			}
			fresh[w.shape] = append(fresh[w.shape], w)
		}
		freshWaiters[w.id] = append(freshWaiters[w.id], w)
	}
	b.mu.Unlock()

	for _, bw := range resume {
		b.emit(BatchEvent{ID: bw.id, Phase: bw.phase, Status: "resumed", Requests: len(bw.ids)})
		go b.watch(bw)
	}
	for _, shape := range shapes {
		go b.submit(fresh[shape], freshWaiters)
	}
}

// submit posts reqs as one batch and watches it. A 413 (too many requests or
// bytes for this account) halves the batch; any other refusal fails every
// waiting call, fatally when a repeat would be refused the same way.
func (b *batcher) submit(reqs []*batchWaiter, waiters map[string][]*batchWaiter) {
	sub := batchSubmit{Endpoint: batchEndpoint, Model: b.c.opts.Model}
	if len(b.c.opts.ProviderOrder) > 0 {
		sub.Provider = &batchProvider{Only: b.c.opts.ProviderOrder}
	}
	sub.Requests = make([]batchItem, len(reqs))
	for i, w := range reqs {
		sub.Requests[i] = batchItem{CustomID: w.id, Body: w.body}
	}
	payload, err := json.Marshal(sub)
	if err != nil {
		b.fail(reqs, waiters, err)
		return
	}

	var obj batchObject
	for attempt := 0; ; attempt++ {
		var retryAfter time.Duration
		retryAfter, err = b.call(http.MethodPost, "/batches", payload, &obj)
		if err == nil {
			break
		}
		ae, isAPI := err.(*apiError)
		if isAPI && ae.status == http.StatusRequestEntityTooLarge && len(reqs) > 1 {
			half := len(reqs) / 2
			go b.submit(reqs[:half], waiters)
			b.submit(reqs[half:], waiters)
			return
		}
		if isAPI && ae.permanent() || isAPI && ae.status == http.StatusRequestEntityTooLarge ||
			isAPI && ae.status == http.StatusUnprocessableEntity || attempt >= b.c.opts.MaxRetries {
			if isAPI && ae.status != http.StatusTooManyRequests && ae.status < 500 {
				ae.fatal = true
			}
			b.fail(reqs, waiters, err)
			return
		}
		time.Sleep(backoff(attempt, retryAfter))
	}

	bw := &batchWatch{id: obj.ID, created: time.Now(), phase: reqs[0].phase, polling: true, waiters: map[string][]*batchWaiter{}}
	b.mu.Lock()
	for _, w := range reqs {
		bw.ids = append(bw.ids, w.id)
		bw.waiters[w.id] = waiters[w.id]
		b.inflight[w.id] = bw
	}
	b.mu.Unlock()
	b.saveRecord(batchRecord{ID: obj.ID, Model: b.c.opts.Model, Created: obj.CreatedAt, Requests: bw.ids})
	ev := b.event(&obj)
	ev.Phase, ev.Status, ev.Requests = bw.phase, "submitted", len(reqs)
	b.emit(ev)
	b.watch(bw)
}

func (b *batcher) fail(reqs []*batchWaiter, waiters map[string][]*batchWaiter, err error) {
	for _, w := range reqs {
		for _, x := range waiters[w.id] {
			x.ch <- batchReply{err: err}
		}
	}
}

func (b *batcher) event(o *batchObject) BatchEvent {
	e := BatchEvent{ID: o.ID, Status: o.Status, Requests: o.Counts.Total,
		Completed: o.Counts.Completed, Failed: o.Counts.Failed, Provider: o.Provider}
	if o.ExpiresAt != nil {
		e.ExpiresAt = time.Unix(*o.ExpiresAt, 0)
	}
	if o.Usage != nil && o.Usage.Cost != nil {
		e.Cost = *o.Usage.Cost
	}
	if o.Error != nil {
		e.Message = o.Error.Message
	}
	return e
}

// watch polls one batch to a final state and delivers its results. It stops
// early, leaving the journal record in place, once every waiting call is gone.
func (b *batcher) watch(bw *batchWatch) {
	delay := b.pollBase()
	maxDelay := delay * batchPollGrowth
	shown := ""
	for {
		if !b.sleep(bw, delay) {
			return
		}
		var obj batchObject
		retryAfter, err := b.call(http.MethodGet, "/batches/"+bw.id, nil, &obj)
		if err != nil {
			ae, isAPI := err.(*apiError)
			switch {
			case isAPI && ae.status == http.StatusPaymentRequired:
				// Finished, but the balance does not cover it: results are
				// withheld until a top-up. Keep the record — the re-run collects.
				ae.fatal = true
				ae.msg += " (top up, then re-run: the finished batch is collected, not resubmitted)"
				b.deliver(bw, nil, err)
				return
			case isAPI && (ae.status == http.StatusUnauthorized || ae.status == http.StatusForbidden):
				// The key stopped working mid-wait. The batch is still there for
				// a run with a valid key, so the record stays.
				ae.fatal = true
				b.deliver(bw, nil, err)
				return
			case isAPI && ae.status == http.StatusNotFound && time.Since(bw.created) < batchVisibilityGrace:
				// Not visible yet: keep polling.
			case isAPI && (ae.status == http.StatusNotFound || ae.status == http.StatusGone):
				b.removeRecord(bw.id)
				ae.status = http.StatusBadGateway // retryable: the request is submitted afresh
				b.deliver(bw, nil, err)
				return
			}
			// Network trouble, 429, 5xx: the batch is unaffected, keep polling.
			delay = min(max(delay*2, retryAfter), maxDelay)
			continue
		}
		if line := fmt.Sprintf("%s %d %d", obj.Status, obj.Counts.Completed, obj.Counts.Failed); line != shown {
			shown = line
			ev := b.event(&obj)
			ev.Phase = bw.phase
			if strings.Contains(strings.ToLower(ev.Message), "reasoning is mandatory") {
				ev.Message = "this model cannot switch reasoning off; resubmitting at the minimal effort tier (nothing was charged)"
			}
			b.emit(ev)
		}
		if batchFinal(obj.Status) {
			b.removeRecord(bw.id)
			b.deliver(bw, &obj, nil)
			return
		}
		delay = min(delay*2, maxDelay)
	}
}

// sleep waits d, or returns false once no call is waiting on bw any more.
func (b *batcher) sleep(bw *batchWatch, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		b.mu.Lock()
		alive := false
		for _, ws := range bw.waiters {
			for _, w := range ws {
				alive = alive || w.ctx.Err() == nil
			}
		}
		if !alive {
			bw.waiters = map[string][]*batchWaiter{}
			bw.polling = false // a later request for this batch starts a new watch
			b.mu.Unlock()
			return false
		}
		b.mu.Unlock()
		left := time.Until(deadline)
		if left <= 0 {
			return true
		}
		time.Sleep(min(left, time.Second))
	}
}

// deliver hands every waiting call its result and forgets the batch. obj is
// nil when the batch could not be read at all (err says why).
func (b *batcher) deliver(bw *batchWatch, obj *batchObject, err error) {
	b.mu.Lock()
	waiters := bw.waiters
	bw.waiters = map[string][]*batchWaiter{}
	for _, id := range bw.ids {
		if b.inflight[id] == bw {
			delete(b.inflight, id)
		}
	}
	b.mu.Unlock()

	results := map[string]*batchResult{}
	if obj != nil {
		for i := range obj.Results {
			results[obj.Results[i].CustomID] = &obj.Results[i]
		}
		// A batch that failed as a whole (validation, provider refusal) has no
		// per-request results: one error for everyone, and no point repeating.
		if obj.Status == "failed" && len(results) == 0 {
			msg := "batch failed"
			if obj.Error != nil && obj.Error.Message != "" {
				msg = obj.Error.Message
			}
			err = &apiError{status: http.StatusBadRequest, msg: clip(msg, 300), provider: b.c.providerLabel(), fatal: true}
		}
	}
	for id, ws := range waiters {
		rep := batchReply{err: err}
		if err == nil {
			rep = b.reply(obj, results[id])
		}
		for _, w := range ws {
			w.ch <- rep
		}
	}
}

func (b *batcher) reply(obj *batchObject, r *batchResult) batchReply {
	label := b.c.providerLabel()
	switch {
	case r == nil:
		return batchReply{err: fmt.Errorf("batch %s %s without a result for this request", obj.ID, obj.Status)}
	case r.Response != nil && len(r.Response.Body) > 0:
		rep := batchReply{status: r.Response.StatusCode, body: r.Response.Body, provider: obj.Provider}
		if u := obj.Usage; u != nil && u.Cost != nil && u.TotalTokens > 0 {
			rep.tokenCost = *u.Cost / float64(u.TotalTokens)
		}
		return rep
	case r.Error != nil:
		status := http.StatusBadGateway
		if r.Response != nil && r.Response.StatusCode != 0 {
			status = r.Response.StatusCode
		}
		return batchReply{err: &apiError{status: status, msg: clip(r.Error.Message, 300), provider: label}}
	}
	return batchReply{err: fmt.Errorf("batch %s: empty result for this request", obj.ID)}
}

// call makes one Batch API request and decodes a 2xx body into out.
func (b *batcher) call(method, path string, payload []byte, out any) (time.Duration, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, b.c.opts.BaseURL+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+b.c.opts.APIKey)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.c.opts.Referer != "" {
		req.Header.Set("HTTP-Referer", b.c.opts.Referer)
	}
	if b.c.opts.Title != "" {
		req.Header.Set("X-Title", b.c.opts.Title)
	}
	resp, err := b.c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(raw))
		var e struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != nil && e.Error.Message != "" {
			msg = e.Error.Message
		}
		return parseRetryAfter(resp.Header.Get("Retry-After")),
			&apiError{status: resp.StatusCode, msg: clip(msg, 300), provider: b.c.providerLabel()}
	}
	return 0, json.Unmarshal(raw, out)
}

// loadJournalLocked registers the batches earlier runs left in flight. Records
// of another model, or past the retention window, are not this client's to
// answer.
func (b *batcher) loadJournalLocked() {
	if b.loaded {
		return
	}
	b.loaded = true
	dir := b.c.opts.BatchDir
	if dir == "" {
		return
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var rec batchRecord
		if json.Unmarshal(raw, &rec) != nil || rec.ID == "" {
			continue
		}
		if time.Since(time.Unix(rec.Created, 0)) > batchRetention {
			_ = os.Remove(f)
			continue
		}
		if BaseModel(rec.Model) != BaseModel(b.c.opts.Model) {
			continue
		}
		bw := &batchWatch{id: rec.ID, created: time.Unix(rec.Created, 0), ids: rec.Requests, waiters: map[string][]*batchWaiter{}}
		for _, id := range rec.Requests {
			b.inflight[id] = bw
		}
	}
}

func (b *batcher) recordPath(id string) string {
	return filepath.Join(b.c.opts.BatchDir, id+".json")
}

func (b *batcher) saveRecord(rec batchRecord) {
	if b.c.opts.BatchDir == "" {
		return
	}
	raw, err := json.Marshal(rec)
	if err != nil || os.MkdirAll(b.c.opts.BatchDir, 0o755) != nil {
		return
	}
	tmp := b.recordPath(rec.ID) + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, b.recordPath(rec.ID))
	}
}

func (b *batcher) removeRecord(id string) {
	if b.c.opts.BatchDir != "" {
		_ = os.Remove(b.recordPath(id))
	}
}
