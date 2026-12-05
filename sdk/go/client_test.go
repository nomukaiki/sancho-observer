package sancho

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCollector records Export requests and answers with respond (200 {} by default).
type fakeCollector struct {
	*httptest.Server
	mu       sync.Mutex
	requests []capturedRequest
	respond  func(n int, w http.ResponseWriter) // n: 0-based request number
	// Agent companion settings requests are kept apart; without configRespond the
	// collector answers 404 (no settings), which stops the SDK from polling.
	configRequests []capturedRequest
	configRespond  func(w http.ResponseWriter)
}

type capturedRequest struct {
	header http.Header
	path   string
	raw    map[string]any
	body   exportRequest
	at     time.Time
}

func newFakeCollector(t *testing.T) *fakeCollector {
	t.Helper()
	fc := &fakeCollector{}
	fc.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		cr := capturedRequest{header: r.Header.Clone(), path: r.URL.Path, at: time.Now()}
		if err := json.Unmarshal(data, &cr.raw); err != nil {
			t.Errorf("collector: body is not JSON: %v", err)
		}
		_ = json.Unmarshal(data, &cr.body)
		fc.mu.Lock()
		if r.URL.Path == companionPath {
			fc.configRequests = append(fc.configRequests, cr)
			respond := fc.configRespond
			fc.mu.Unlock()
			if respond == nil {
				http.NotFound(w, r)
				return
			}
			respond(w)
			return
		}
		n := len(fc.requests)
		fc.requests = append(fc.requests, cr)
		respond := fc.respond
		fc.mu.Unlock()
		if respond != nil {
			respond(n, w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"acceptedEvents": 1}`)
	}))
	t.Cleanup(fc.Close)
	return fc
}

func (fc *fakeCollector) setRespond(f func(n int, w http.ResponseWriter)) {
	fc.mu.Lock()
	fc.respond = f
	fc.mu.Unlock()
}

func (fc *fakeCollector) snapshot() []capturedRequest {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return append([]capturedRequest(nil), fc.requests...)
}

func (fc *fakeCollector) events() []wireEvent {
	var out []wireEvent
	for _, r := range fc.snapshot() {
		out = append(out, r.body.Events...)
	}
	return out
}

func connectError(status int, code string) func(int, http.ResponseWriter) {
	return func(_ int, w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"code":"`+code+`","message":"test"}`)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// testClient returns an enabled client sending to fc, logging to a buffer.
func testClient(t *testing.T, fc *fakeCollector, o Options) (*Client, *syncBuffer) {
	t.Helper()
	if o.Token == "" {
		o.Token = "test-token"
	}
	o.Endpoint = fc.URL + "/"
	if o.FlushInterval == 0 {
		o.FlushInterval = time.Hour // tests flush explicitly unless they say otherwise
	}
	stderr := &syncBuffer{}
	c := newClient(resolveConfig(&o), stderr)
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return c, stderr
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestExportJSONBody(t *testing.T) {
	fc := newFakeCollector(t)
	c, _ := testClient(t, fc, Options{ServerName: "issues", ServerVersion: "1.4.0", Attributes: map[string]string{"env": "test"}})
	code := int32(-32602)
	start := time.Unix(1795944255, 105404000)
	c.Record(Event{
		EventID: "0f9d6b1e-6f53-4a7e-9a0e-3c1b7c2f1d11", StartTime: start, Duration: 1530 * time.Microsecond,
		Method: "tools/call", Target: "search_issues", Status: StatusProtocolError, ErrorCode: &code,
		Client: ClientInfo{Name: "claude-code", Version: "2.3.1"}, ProtocolVersion: "2026-07-28",
		Transport: TransportStdio, TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", SpanID: "00f067aa0ba902b7",
		RequestBytes: 412, ResponseBytes: 9811,
	})
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := fc.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.path != "/sancho.collector.v1.CollectorService/Export" {
		t.Errorf("path = %q", r.path)
	}
	if got := r.header.Get("Authorization"); got != "Bearer test-token" {
		t.Errorf("Authorization = %q", got)
	}
	if got := r.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	res := r.raw["resource"].(map[string]any)
	for k, want := range map[string]string{"sdkName": "sancho-go", "sdkVersion": Version, "sdkLanguage": "go", "serverName": "issues", "serverVersion": "1.4.0", "instanceId": c.InstanceID()} {
		if res[k] != want {
			t.Errorf("resource.%s = %v, want %q", k, res[k], want)
		}
	}
	if res["attributes"].(map[string]any)["env"] != "test" {
		t.Errorf("resource.attributes = %v", res["attributes"])
	}
	ev := r.raw["events"].([]any)[0].(map[string]any)
	want := map[string]any{
		"eventId":           "0f9d6b1e-6f53-4a7e-9a0e-3c1b7c2f1d11",
		"startTimeUnixNano": "1795944255105404000", // 64-bit integers are strings
		"durationUs":        "1530",
		"method":            "tools/call",
		"target":            "search_issues",
		"status":            "CALL_STATUS_PROTOCOL_ERROR", // enums are names
		"errorCode":         float64(-32602),
		"protocolVersion":   "2026-07-28",
		"transport":         "TRANSPORT_STDIO",
		"traceId":           "4bf92f3577b34da6a3ce929d0e0e4736",
		"spanId":            "00f067aa0ba902b7",
		"requestBytes":      float64(412),
		"responseBytes":     float64(9811),
		"client":            map[string]any{"name": "claude-code", "version": "2.3.1"},
	}
	for k, v := range want {
		gotJSON, _ := json.Marshal(ev[k])
		wantJSON, _ := json.Marshal(v)
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("event.%s = %s, want %s", k, gotJSON, wantJSON)
		}
	}
	if _, ok := ev["payload"]; ok {
		t.Error("payload sent without opt-in")
	}
}

func TestRecordFillsDefaults(t *testing.T) {
	fc := newFakeCollector(t)
	c, _ := testClient(t, fc, Options{})
	c.Record(Event{Method: "ping"})
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	ev := fc.events()[0]
	if len(ev.EventID) != 36 || ev.EventID[14] != '4' {
		t.Errorf("eventId = %q, want a UUID v4", ev.EventID)
	}
	if ev.Status != StatusOK || len(ev.TraceID) != 32 || len(ev.SpanID) != 16 || ev.StartTimeUnixNano == "0" {
		t.Errorf("defaults not filled: %+v", ev)
	}
}

func TestBatchingByCountAndSize(t *testing.T) {
	fc := newFakeCollector(t)
	c, _ := testClient(t, fc, Options{FlushAt: 100})
	for range 99 {
		c.Record(Event{Method: "ping"})
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(fc.snapshot()); n != 0 {
		t.Fatalf("sent %d batches before reaching FlushAt", n)
	}
	c.Record(Event{Method: "ping"})
	waitFor(t, "a batch at 100 events", func() bool { return len(fc.events()) == 100 })

	// A large backlog is split into requests of at most 1000 events.
	c2, _ := testClient(t, fc, Options{FlushAt: 5000, MaxQueue: 5000})
	for range 2500 {
		c2.Record(Event{Method: "ping"})
	}
	if err := c2.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, r := range fc.snapshot()[1:] {
		if len(r.body.Events) > maxBatchEvents {
			t.Errorf("batch of %d events", len(r.body.Events))
		}
		for _, e := range r.body.Events {
			ids[e.EventID] = true
		}
	}
	if len(ids) != 2500 {
		t.Errorf("delivered %d distinct events, want 2500", len(ids))
	}
}

func TestBatchingByInterval(t *testing.T) {
	fc := newFakeCollector(t)
	c, _ := testClient(t, fc, Options{FlushInterval: 50 * time.Millisecond})
	c.Record(Event{Method: "ping"})
	waitFor(t, "a timed flush", func() bool { return len(fc.events()) == 1 })
}

func TestQueueDropsOldest(t *testing.T) {
	fc := newFakeCollector(t)
	c, _ := testClient(t, fc, Options{MaxQueue: 3, FlushAt: 1000})
	for _, m := range []string{"a", "b", "c", "d", "e"} {
		c.Record(Event{Method: m})
	}
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range fc.events() {
		got = append(got, e.Method)
	}
	if strings.Join(got, ",") != "c,d,e" {
		t.Errorf("sent %v, want the newest three", got)
	}
}

func TestRetryReusesEventIDs(t *testing.T) {
	fc := newFakeCollector(t)
	fc.setRespond(func(n int, w http.ResponseWriter) {
		switch n {
		case 0:
			connectError(http.StatusServiceUnavailable, "unavailable")(n, w)
		case 1:
			w.Header().Set("Retry-After", "1")
			connectError(http.StatusTooManyRequests, "resource_exhausted")(n, w)
		default:
			_, _ = io.WriteString(w, `{"acceptedEvents": 2}`)
		}
	})
	c, _ := testClient(t, fc, Options{FlushAt: 2, FlushInterval: 20 * time.Millisecond})
	c.Record(Event{Method: "tools/call"})
	c.Record(Event{Method: "tools/list"})
	waitFor(t, "three attempts", func() bool { return len(fc.snapshot()) >= 3 })
	time.Sleep(100 * time.Millisecond)

	reqs := fc.snapshot()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3 (2 failures + 1 success)", len(reqs))
	}
	idsOf := func(r capturedRequest) string {
		var ids []string
		for _, e := range r.body.Events {
			ids = append(ids, e.EventID)
		}
		return strings.Join(ids, ",")
	}
	for i := 1; i < 3; i++ {
		if idsOf(reqs[i]) != idsOf(reqs[0]) {
			t.Errorf("attempt %d sent %s, want the same event ids %s", i, idsOf(reqs[i]), idsOf(reqs[0]))
		}
	}
	if gap := reqs[2].at.Sub(reqs[1].at); gap < 900*time.Millisecond {
		t.Errorf("retried after %s, want Retry-After (1s) honoured", gap)
	}
}

func TestBackoffMsHonoured(t *testing.T) {
	fc := newFakeCollector(t)
	fc.setRespond(func(n int, w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"acceptedEvents": 1, "backoffMs": 600}`)
	})
	c, _ := testClient(t, fc, Options{FlushAt: 1, FlushInterval: 10 * time.Millisecond})
	c.Record(Event{Method: "a"})
	waitFor(t, "first batch", func() bool { return len(fc.snapshot()) == 1 })
	c.Record(Event{Method: "b"})
	waitFor(t, "second batch", func() bool { return len(fc.snapshot()) == 2 })
	reqs := fc.snapshot()
	if gap := reqs[1].at.Sub(reqs[0].at); gap < 500*time.Millisecond {
		t.Errorf("second batch after %s, want >= backoffMs", gap)
	}
}

func TestUnauthenticatedStopsSending(t *testing.T) {
	fc := newFakeCollector(t)
	fc.setRespond(connectError(http.StatusUnauthorized, "unauthenticated"))
	c, stderr := testClient(t, fc, Options{})
	c.Record(Event{Method: "ping"})
	_ = c.Flush(context.Background())
	c.Record(Event{Method: "ping"})
	c.RecordCatalog(Catalog{})
	_ = c.Flush(context.Background())
	_ = c.Flush(context.Background())
	if n := len(fc.snapshot()); n != 1 {
		t.Errorf("sent %d requests, want 1: the client must stop after unauthenticated", n)
	}
	if n := strings.Count(stderr.String(), "rejected SANCHO_TOKEN"); n != 1 {
		t.Errorf("logged %d times to stderr, want once: %q", n, stderr.String())
	}
}

func TestInvalidArgumentDropsBatch(t *testing.T) {
	fc := newFakeCollector(t)
	fc.setRespond(func(n int, w http.ResponseWriter) {
		if n == 0 {
			connectError(http.StatusBadRequest, "invalid_argument")(n, w)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	})
	c, _ := testClient(t, fc, Options{})
	c.Record(Event{Method: "bad"})
	_ = c.Flush(context.Background())
	c.Record(Event{Method: "good"})
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := fc.snapshot()
	if len(reqs) != 2 || len(reqs[1].body.Events) != 1 || reqs[1].body.Events[0].Method != "good" {
		t.Errorf("the rejected batch was resent: %+v", reqs)
	}
}

func TestShutdownFlushes(t *testing.T) {
	fc := newFakeCollector(t)
	c, _ := testClient(t, fc, Options{})
	c.Record(Event{Method: "ping"})
	if err := c.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fc.events()) != 1 {
		t.Fatal("shutdown did not flush")
	}
	c.Record(Event{Method: "after"}) // discarded, must not panic
	if err := c.Flush(context.Background()); err == nil {
		t.Error("Flush after Shutdown should report the client is shut down")
	}
	if err := c.Shutdown(context.Background()); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}
}

func TestShutdownHonoursContext(t *testing.T) {
	fc := newFakeCollector(t)
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	fc.setRespond(func(int, http.ResponseWriter) { <-block })
	c, _ := testClient(t, fc, Options{})
	c.Record(Event{Method: "ping"})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_ = c.Shutdown(ctx)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Shutdown took %s with a 200ms context", d)
	}
}

func TestDisabledClients(t *testing.T) {
	t.Setenv("SANCHO_TOKEN", "")
	t.Setenv("SANCHO_ENDPOINT", "")
	var nilClient *Client
	for name, c := range map[string]*Client{"nil": nilClient, "no token": NewClient(nil)} {
		if c.Enabled() {
			t.Errorf("%s: enabled", name)
		}
		c.Record(Event{})
		c.RecordCatalog(Catalog{})
		c.Attach(nil)
		if err := c.Flush(context.Background()); err != nil {
			t.Errorf("%s: Flush: %v", name, err)
		}
		if err := c.Shutdown(context.Background()); err != nil {
			t.Errorf("%s: Shutdown: %v", name, err)
		}
	}

	stderr := &syncBuffer{}
	c := newClient(resolveConfig(&Options{Token: "t"}), stderr)
	if c.Enabled() || !strings.Contains(stderr.String(), "SANCHO_ENDPOINT") {
		t.Errorf("token without endpoint: enabled=%v stderr=%q", c.Enabled(), stderr.String())
	}
}

func TestEnvConfig(t *testing.T) {
	t.Setenv("SANCHO_TOKEN", "env-token")
	t.Setenv("SANCHO_ENDPOINT", "https://collector.example.com/")
	t.Setenv("SANCHO_SERVER_NAME", "env-name")
	t.Setenv("SANCHO_CAPTURE_PAYLOADS", "true")
	t.Setenv("SANCHO_DEBUG", "1")
	cfg := resolveConfig(nil)
	if cfg.token != "env-token" || cfg.endpoint != "https://collector.example.com" || cfg.serverName != "env-name" || cfg.capture != captureOn || !cfg.debug {
		t.Errorf("env not applied: %+v", cfg)
	}
	cfg = resolveConfig(&Options{Token: "code", ServerName: "code-name", CapturePayloads: Bool(false), Debug: Bool(false)})
	if cfg.token != "code" || cfg.serverName != "code-name" || cfg.capture != captureOff || cfg.debug {
		t.Errorf("options must override env: %+v", cfg)
	}
}

func TestPayloadRedactionAndTruncation(t *testing.T) {
	got, truncated := redactAndTruncate(`{"query":"x","apiKey":"s3cr3t","nested":[{"Password":"p","n":1}],"auth":{"access_token":"t"}}`, nil)
	if truncated || strings.Contains(got, "s3cr3t") || strings.Contains(got, `"p"`) || strings.Contains(got, `"t"`) || !strings.Contains(got, `"query":"x"`) {
		t.Errorf("redacted = %s", got)
	}
	big := `{"text":"` + strings.Repeat("é", maxPayload) + `"}`
	got, truncated = redactAndTruncate(big, nil)
	if !truncated || len(got) > maxPayload || !utf8Valid(got) {
		t.Errorf("truncated=%v len=%d", truncated, len(got))
	}
	if got, _ := redactAndTruncate("not json", nil); got != "not json" {
		t.Errorf("non-JSON = %q", got)
	}

	for key, want := range map[string]bool{"access_token": true, "X-Api-Key": true, "Authorization": true,
		"client.secret": true, "sessionId": true, "max_tokens": false, "author": false, "query": false} {
		if DefaultRedactKey(key) != want {
			t.Errorf("DefaultRedactKey(%q) = %v, want %v", key, !want, want)
		}
	}

	// Event payloads are only sent with the opt-in.
	e := Event{Payload: &Payload{ArgumentsJSON: `{"token":"x"}`}}
	if w := e.toWire(false, DefaultRedactKey); w.Payload != nil {
		t.Error("payload kept without opt-in")
	}
	if w := e.toWire(true, DefaultRedactKey); w.Payload == nil || strings.Contains(w.Payload.ArgumentsJSON, `"x"`) {
		t.Errorf("payload = %+v", w.Payload)
	}
	if w := (&Event{ErrorMessage: strings.Repeat("a", 5000)}).toWire(false, nil); len(w.ErrorMessage) != maxErrorMessage {
		t.Errorf("error message length %d", len(w.ErrorMessage))
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "\uFFFD") == s }

func TestParseTraceparent(t *testing.T) {
	tr, sp := parseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if tr != "4bf92f3577b34da6a3ce929d0e0e4736" || sp != "00f067aa0ba902b7" {
		t.Errorf("got %q %q", tr, sp)
	}
	for _, bad := range []string{"", "garbage", "00-4bf92f3577b34da6a3ce929d0e0e473-00f067aa0ba902b7-01",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01", "00-4bf92f3577b34da6a3ce929d0e0e47zz-00f067aa0ba902b7-01"} {
		if tr, sp := parseTraceparent(bad); tr != "" || sp != "" {
			t.Errorf("parseTraceparent(%q) = %q %q", bad, tr, sp)
		}
	}
}

func TestCatalogHashIsStable(t *testing.T) {
	a := Catalog{Tools: []CatalogTool{{Name: "b"}, {Name: "a"}}, Resources: []CatalogResource{{URI: "x://1"}, {URI: "x://{id}", IsTemplate: true}}}
	b := Catalog{Tools: []CatalogTool{{Name: "a"}, {Name: "b"}}, Resources: []CatalogResource{{URI: "x://{id}", IsTemplate: true}, {URI: "x://1"}}}
	if a.Hash() != b.Hash() {
		t.Error("hash depends on order")
	}
	b.Tools[0].Description = "changed"
	if a.Hash() == b.Hash() {
		t.Error("hash ignores a change")
	}
}

func TestResourceTarget(t *testing.T) {
	var ri resourceIndex
	ri.set([]CatalogResource{
		{URI: "file:///readme.md"},
		{URI: "issues://{project}/{id}", IsTemplate: true},
		{URI: "file:///{+path}", IsTemplate: true},
	})
	for uri, want := range map[string]string{
		"file:///readme.md":   "file:///readme.md",
		"issues://sancho/42":  "issues://{project}/{id}",
		"file:///src/main.go": "file:///{+path}",
		"other://x":           "other://x",
	} {
		if got := ri.target(uri); got != want {
			t.Errorf("target(%q) = %q, want %q", uri, got, want)
		}
	}
}
