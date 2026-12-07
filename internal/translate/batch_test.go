package translate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBatchAPI is a minimal OpenRouter Batch API: POST /batches stores the
// submission, GET /batches/{id} reports it in_progress once and then lets
// finish decide how it ended. Any synchronous call fails the test.
type fakeBatchAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	subs    []fakeSub // in submission order
	raws    []string  // raw submit bodies
	polls   map[string]int
	maxReqs int // > 0: answer 413 above this many requests
	// finish builds the final batch object for a submission; nil = every
	// request completes with reply(body).
	finish func(n int, sub fakeSub) map[string]any
	// reply is the model's message content for one request body.
	reply func(body map[string]any) string
	hold  bool // keep every batch in_progress
	// invisible > 0: GET answers 404 for this many polls of a new batch, as
	// the real API does for a few seconds after the submit.
	invisible int
}

type fakeSub struct {
	ID       string
	Model    string           `json:"model"`
	Endpoint string           `json:"endpoint"`
	Provider map[string]any   `json:"provider"`
	Requests []fakeSubRequest `json:"requests"`
}

type fakeSubRequest struct {
	CustomID string         `json:"custom_id"`
	Body     map[string]any `json:"body"`
}

func newFakeBatchAPI(t *testing.T) *fakeBatchAPI {
	f := &fakeBatchAPI{t: t, polls: map[string]int{}}
	f.reply = func(body map[string]any) string { return `{"1":"ok"}` }
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeBatchAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/batches":
		raw, _ := io.ReadAll(r.Body)
		var sub fakeSub
		if err := json.Unmarshal(raw, &sub); err != nil {
			f.t.Errorf("submit body: %v", err)
		}
		if f.maxReqs > 0 && len(sub.Requests) > f.maxReqs {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			fmt.Fprint(w, `{"error":{"code":413,"message":"too many requests in one batch"}}`)
			return
		}
		sub.ID = fmt.Sprintf("batch-%d", len(f.subs)+1)
		f.subs = append(f.subs, sub)
		f.raws = append(f.raws, string(raw))
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": sub.ID, "status": "validating",
			"provider": "Google", "created_at": time.Now().Unix(),
			"request_counts": map[string]int{"total": len(sub.Requests)}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/batches/"):
		id := strings.TrimPrefix(r.URL.Path, "/batches/")
		for n, sub := range f.subs {
			if sub.ID != id {
				continue
			}
			f.polls[id]++
			if f.polls[id] <= f.invisible {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprintf(w, `{"error":{"code":404,"message":"Batch job %s not found."}}`, id)
				return
			}
			if f.hold || f.polls[id] == f.invisible+1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "in_progress",
					"request_counts": map[string]int{"total": len(sub.Requests)}})
				return
			}
			obj := f.completed(sub)
			if f.finish != nil {
				obj = f.finish(n, sub)
			}
			_ = json.NewEncoder(w).Encode(obj)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"code":404,"message":"Batch not found."}}`)
	default:
		f.t.Errorf("unexpected %s %s — a batch model must never hit the synchronous API", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// completed answers every request, in REVERSE order: results are matched by
// custom_id, never by position.
func (f *fakeBatchAPI) completed(sub fakeSub) map[string]any {
	results := make([]map[string]any, 0, len(sub.Requests))
	for i := len(sub.Requests) - 1; i >= 0; i-- {
		rq := sub.Requests[i]
		results = append(results, map[string]any{"custom_id": rq.CustomID, "error": nil,
			"response": map[string]any{"status_code": 200, "body": map[string]any{
				"provider": "Google",
				"choices": []map[string]any{{"finish_reason": "stop",
					"message": map[string]any{"content": f.reply(rq.Body)}}},
			}}})
	}
	return map[string]any{"id": sub.ID, "status": "completed", "provider": "Google",
		"request_counts": map[string]int{"total": len(sub.Requests), "completed": len(sub.Requests)},
		"usage":          map[string]any{"cost": 0.0012}, "results": results}
}

func (f *fakeBatchAPI) failed(sub fakeSub, msg string) map[string]any {
	return map[string]any{"id": sub.ID, "status": "failed", "results": nil,
		"request_counts": map[string]int{"total": len(sub.Requests), "failed": len(sub.Requests)},
		"error":          map[string]any{"message": msg}}
}

func (f *fakeBatchAPI) client(dir string, more ...func(*Options)) *Client {
	o := Options{Provider: ProviderOpenRouter, BaseURL: f.srv.URL, APIKey: "k",
		Model: "google/gemini-3.8-flash:batch", BatchDir: dir,
		BatchWindow: 30 * time.Millisecond, BatchPoll: 2 * time.Millisecond}
	for _, m := range more {
		m(&o)
	}
	return NewClient(o)
}

func (f *fakeBatchAPI) submissions() []fakeSub {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSub(nil), f.subs...)
}

// userOf returns the user message of a request body.
func userOf(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	last, _ := msgs[len(msgs)-1].(map[string]any)
	s, _ := last["content"].(string)
	return s
}

func TestBatchCoalescesAConcurrentPhaseIntoOneBatch(t *testing.T) {
	f := newFakeBatchAPI(t)
	// Each reply echoes its own request, so a mismatched delivery shows.
	f.reply = func(body map[string]any) string { return fmt.Sprintf(`{"1":%q}`, "tr:"+userOf(body)) }
	c := f.client(t.TempDir(), func(o *Options) {
		o.ProviderSort, o.ProviderOrder = "throughput", []string{"google-vertex"}
		o.JSONMode = true
	})

	const n = 25
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			user := fmt.Sprintf(`[{"id":"1","src":"sentence %d"}]`, i)
			out, err := c.TranslateText(context.Background(), "sys", user)
			if err != nil {
				t.Errorf("request %d: %v", i, err)
				return
			}
			if out["1"] != "tr:"+user {
				t.Errorf("request %d got another request's reply: %q", i, out["1"])
			}
		})
	}
	wg.Wait()

	subs := f.submissions()
	if len(subs) != 1 || len(subs[0].Requests) != n {
		t.Fatalf("want 1 batch of %d requests, got %d batch(es)", n, len(subs))
	}
	sub := subs[0]
	if sub.Model != "google/gemini-3.8-flash:batch" || sub.Endpoint != "/v1/chat/completions" {
		t.Errorf("batch envelope: model %q endpoint %q", sub.Model, sub.Endpoint)
	}
	if raw := f.raws[0]; strings.Index(raw, `"requests"`) < strings.Index(raw, `"provider"`) {
		t.Errorf(`"requests" must be the last field of the submission`)
	}
	if only, _ := sub.Provider["only"].([]any); len(only) != 1 || only[0] != "google-vertex" {
		t.Errorf("provider pin not carried at batch level: %v", sub.Provider)
	}
	if _, ok := sub.Requests[0].Body["provider"]; ok {
		t.Errorf("per-request provider routing is rejected by the Batch API")
	}
	if _, ok := sub.Requests[0].Body["response_format"]; ok {
		t.Errorf("JSON mode must stay off in batch requests: it flattens nested replies")
	}
}

func TestBatchWaitsOutTheVisibilityLagAfterSubmit(t *testing.T) {
	f := newFakeBatchAPI(t)
	f.invisible = 3
	out, err := f.client(t.TempDir()).TranslateText(context.Background(), "sys", `[{"id":"1","src":"Hi"}]`)
	if err != nil || out["1"] != "ok" {
		t.Fatalf("call: %v, %v", out, err)
	}
	if n := len(f.submissions()); n != 1 {
		t.Errorf("submitted %d times — a 404 right after the submit must not resubmit", n)
	}
}

func TestBatchReasoningMandatoryResubmitsWithEffort(t *testing.T) {
	f := newFakeBatchAPI(t)
	f.finish = func(n int, sub fakeSub) map[string]any {
		if rs, _ := sub.Requests[0].Body["reasoning"].(map[string]any); rs["effort"] != "minimal" {
			return f.failed(sub, "Failed to lower batch request 'x' to the provider wire: "+
				"Reasoning is mandatory for this endpoint and cannot be disabled.")
		}
		return f.completed(sub)
	}
	c := f.client(t.TempDir(), func(o *Options) { o.MaxRetries = 1 })
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Go(func() {
			if _, err := c.TranslateText(context.Background(), "sys", fmt.Sprintf(`[{"id":"1","src":"%d"}]`, i)); err != nil {
				t.Errorf("request %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	subs := f.submissions()
	if len(subs) != 2 || len(subs[1].Requests) != 3 {
		t.Fatalf("want the rejected batch plus ONE resubmission of all 3, got %d batch(es)", len(subs))
	}
	// The next run, with its own client, must not pay the rejection again.
	if _, err := f.client(c.opts.BatchDir).TranslateText(context.Background(), "sys", `[{"id":"1","src":"new"}]`); err != nil {
		t.Fatal(err)
	}
	if n := len(f.submissions()); n != 3 {
		t.Errorf("a later client repeated the rejected batch: %d submissions, want 3", n)
	}
	if subs[0].Requests[0].CustomID != subs[1].Requests[0].CustomID &&
		subs[0].Requests[0].CustomID != subs[1].Requests[1].CustomID &&
		subs[0].Requests[0].CustomID != subs[1].Requests[2].CustomID {
		t.Errorf("the reasoning shape must not change a request's id")
	}
}

// One batch takes one configuration: OpenRouter refuses a mixed batch whole.
func TestBatchSplitsAWindowByConfiguration(t *testing.T) {
	f := newFakeBatchAPI(t)
	b := f.client(t.TempDir()).batch
	plain := &chatRequest{Model: "m:batch", Temperature: 0.3, Messages: []message{{Role: "user", Content: "a"}}}
	same := &chatRequest{Model: "m:batch", Temperature: 0.3, Messages: []message{{Role: "user", Content: "b"}}}
	jsonMode := &chatRequest{Model: "m:batch", Temperature: 0.3, Messages: []message{{Role: "user", Content: "c"}},
		ResponseFormat: &responseFormat{Type: "json_object"}}
	var wg sync.WaitGroup
	for _, r := range []*chatRequest{plain, same, jsonMode} {
		wg.Go(func() {
			payload, _ := json.Marshal(r)
			if _, _, err := b.do(context.Background(), r, payload, &statRec{}); err != nil {
				t.Errorf("request: %v", err)
			}
		})
	}
	wg.Wait()
	subs := f.submissions()
	if len(subs) != 2 {
		t.Fatalf("want one batch per configuration (2), got %d", len(subs))
	}
	for _, sub := range subs {
		_, first := sub.Requests[0].Body["response_format"]
		for _, rq := range sub.Requests {
			if _, has := rq.Body["response_format"]; has != first {
				t.Errorf("a batch mixes requests with and without response_format")
			}
		}
	}
}

func TestBatchFailureAbortsTheRun(t *testing.T) {
	f := newFakeBatchAPI(t)
	f.finish = func(n int, sub fakeSub) map[string]any { return f.failed(sub, "provider rejected the batch") }
	c := f.client(t.TempDir(), func(o *Options) { o.MaxRetries = 3 })
	_, err := c.TranslateText(context.Background(), "sys", `[{"id":"1","src":"Hi"}]`)
	if err == nil || !strings.Contains(err.Error(), "provider rejected the batch") {
		t.Fatalf("want the batch's own error, got %v", err)
	}
	if abortOnly(err) == nil {
		t.Errorf("a failed batch must abort the run, not be retried round after round")
	}
	if n := len(f.submissions()); n != 1 {
		t.Errorf("a failed batch was resubmitted: %d submissions", n)
	}
}

func TestBatchRetryRidesTheNextBatch(t *testing.T) {
	f := newFakeBatchAPI(t)
	f.reply = func(body map[string]any) string {
		if body["user"] == nil {
			return "sorry, no JSON today"
		}
		return `{"1":"Привет"}`
	}
	c := f.client(t.TempDir(), func(o *Options) { o.MaxRetries = 2 })
	out, err := c.TranslateText(context.Background(), "sys", `[{"id":"1","src":"Hi"}]`)
	if err != nil || out["1"] != "Привет" {
		t.Fatalf("got %v, %v", out, err)
	}
	subs := f.submissions()
	if len(subs) != 2 {
		t.Fatalf("want the bad batch and one retry batch, got %d", len(subs))
	}
	if subs[0].Requests[0].CustomID == subs[1].Requests[0].CustomID {
		t.Errorf("a retry must not share the id of the reply it retries")
	}
}

func TestBatchSplitsWhenTooLarge(t *testing.T) {
	f := newFakeBatchAPI(t)
	f.maxReqs = 3
	c := f.client(t.TempDir())
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			if _, err := c.TranslateText(context.Background(), "sys", fmt.Sprintf(`[{"id":"1","src":"%d"}]`, i)); err != nil {
				t.Errorf("request %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	total := 0
	for _, sub := range f.submissions() {
		if len(sub.Requests) > f.maxReqs {
			t.Errorf("an oversized batch was accepted: %d requests", len(sub.Requests))
		}
		total += len(sub.Requests)
	}
	if total != 10 {
		t.Errorf("split lost or duplicated requests: %d submitted, want 10", total)
	}
}

// The reason the journal exists: an interrupted wait must not buy the batch a
// second time.
func TestBatchResumesFromJournalInsteadOfResubmitting(t *testing.T) {
	f := newFakeBatchAPI(t)
	f.hold = true
	dir := t.TempDir()
	const user = `[{"id":"1","src":"Hi"}]`

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := f.client(dir).TranslateText(ctx, "sys", user)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.submissions()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the batch was never submitted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Wait for the journal record, then interrupt the run mid-poll.
	for {
		if m, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(m) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no journal record written after the submit")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the interrupted call returned no error")
	}

	// "Re-run": a new client, the same cache dir, the same request.
	f.mu.Lock()
	f.hold = false
	f.mu.Unlock()
	var events []string
	var emu sync.Mutex
	c2 := f.client(dir, func(o *Options) {
		o.OnBatch = func(e BatchEvent) { emu.Lock(); events = append(events, e.Status); emu.Unlock() }
	})
	out, err := c2.TranslateText(context.Background(), "sys", user)
	if err != nil || out["1"] != "ok" {
		t.Fatalf("resumed call: %v, %v", out, err)
	}
	if n := len(f.submissions()); n != 1 {
		t.Errorf("the batch was submitted %d times — the re-run paid for it again", n)
	}
	emu.Lock()
	if len(events) == 0 || events[0] != "resumed" {
		t.Errorf("events %v, want a leading \"resumed\"", events)
	}
	emu.Unlock()
	if m, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(m) != 0 {
		t.Errorf("journal not cleared after the batch was collected: %v", m)
	}
	// A different request is not in that batch: it goes out as a new one.
	if _, err := c2.TranslateText(context.Background(), "sys", `[{"id":"1","src":"Bye"}]`); err != nil {
		t.Fatal(err)
	}
	if n := len(f.submissions()); n != 2 {
		t.Errorf("want a second batch for the new request, got %d", n)
	}
}

func TestBatchVariantSharesTheCacheNamespace(t *testing.T) {
	if got := CacheKeyModel("google/gemini-3.8-flash:batch", "abc"); got != CacheKeyModel("google/gemini-3.8-flash", "abc") {
		t.Errorf("cache namespace differs for the batch variant: %q", got)
	}
	a := judgeKey("m:batch", "en", "ru", "src", "tr", nil)
	if b := judgeKey("m", "en", "ru", "src", "tr", nil); a != b {
		t.Errorf("judge verdicts are keyed apart for the batch variant")
	}
	c := NewClient(Options{Provider: ProviderOpenRouter, Model: "m:batch"})
	if c.Model() != "m" || !c.Batched() {
		t.Errorf("Model() = %q, Batched() = %v", c.Model(), c.Batched())
	}
	// ":batch" is an OpenRouter variant; elsewhere a colon is just a tag.
	if o := NewClient(Options{Provider: ProviderOllama, Model: "m:batch"}); o.Batched() {
		t.Errorf("a non-OpenRouter model was routed to the Batch API")
	}
	if c.Workers(4) <= 4 || NewClient(Options{Model: "m"}).Workers(4) != 4 {
		t.Errorf("Workers: a batch client must not cap the phase, a sync one must")
	}
}

// Events name the pass that is waiting, so a supervisor can attach the wait
// to a phase of its own progress display.
func TestBatchEventsCarryThePhase(t *testing.T) {
	f := newFakeBatchAPI(t)
	var mu sync.Mutex
	var seen []string
	c := f.client(t.TempDir(), func(o *Options) {
		o.OnBatch = func(e BatchEvent) { mu.Lock(); seen = append(seen, e.Phase+":"+e.Status); mu.Unlock() }
	})
	if _, err := c.TranslateText(WithPhase(context.Background(), "translate"), "sys", `[{"id":"1","src":"Hi"}]`); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 || seen[0] != "translate:submitted" || seen[len(seen)-1] != "translate:completed" {
		t.Errorf("events %v, want translate:submitted … translate:completed", seen)
	}
}
