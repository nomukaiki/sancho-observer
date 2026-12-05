package sancho

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is the version of this SDK, sent as the resource's sdkVersion.
const Version = "0.3.0"

const (
	sdkName     = "sancho-go"
	sdkLanguage = "go"

	defaultFlushInterval = 2 * time.Second
	defaultFlushAt       = 100
	defaultMaxQueue      = 10_000
	maxBatchEvents       = 1000
	maxBatchCatalogs     = 5
	maxAttempts          = 10
	requestTimeout       = 10 * time.Second
	maxBackoff           = 60 * time.Second
)

// Options configure a [Client]. Fields left at their zero value fall back to the
// environment, then to defaults.
type Options struct {
	// Token is the server token (SANCHO_TOKEN). Without a token the client is disabled
	// and does nothing: no goroutines, no network.
	Token string
	// Endpoint is the collector base URL (SANCHO_ENDPOINT), e.g.
	// "https://collector.example.com". Required; there is no default.
	Endpoint string
	// ServerName and ServerVersion (SANCHO_SERVER_NAME, SANCHO_SERVER_VERSION) default to
	// the instrumented server's Implementation.
	ServerName    string
	ServerVersion string
	// CapturePayloads (SANCHO_CAPTURE_PAYLOADS) sends redacted, truncated (64 KiB)
	// arguments and results with each event. Off by default. The agent companion settings
	// in Sancho can turn it off, or down to arguments only, but never on when it is false.
	CapturePayloads *bool
	// CapturePayloadsRemote (SANCHO_CAPTURE_PAYLOADS=remote) lets the agent companion
	// settings in Sancho decide whether payloads are captured (off until they say so).
	// It overrides CapturePayloads.
	CapturePayloadsRemote bool
	// DisableRemoteConfig (SANCHO_REMOTE_CONFIG=off) stops fetching the agent companion
	// settings from the collector; only these options apply.
	DisableRemoteConfig bool
	// DisableSurveys (SANCHO_SURVEYS=off) never offers the feedback tool to agents and never
	// adds questions to tool results, whatever the agent companion settings say.
	DisableSurveys bool
	// AgentFeedback (SANCHO_AGENT_FEEDBACK=on for {Agent: true}) turns on the built-in result
	// rating (ADR 0017) when the agent companion settings in Sancho do not set it: a tool
	// that rates a result positive or negative, each result's event id in its _meta (and,
	// with Agent, a "Result ID: …" line), and a paragraph in the server instructions.
	AgentFeedback *AgentFeedback
	// Debug (SANCHO_DEBUG) logs diagnostics to stderr.
	Debug *bool
	// RedactKey decides which object keys have their values replaced in captured
	// payloads. Defaults to [DefaultRedactKey].
	RedactKey func(key string) bool
	// Transport overrides the detected transport (stdio unless the request came over HTTP).
	Transport Transport
	// Attributes are low-cardinality labels describing this process (e.g. environment,
	// region), sent with every batch.
	Attributes map[string]string
	// DisableCatalog turns off catalog snapshots in [Instrument] and [Client.Attach].
	DisableCatalog bool

	// Identify returns the end user and account behind a request (ADR 0012), for example
	// from req.GetExtra().TokenInfo set by your OAuth middleware. It is called once per
	// recorded request; fields set with [SetIdentity] in the handler win. Nothing is
	// captured without it or SetIdentity. A panic is recovered and the event is sent
	// without identity.
	Identify func(ctx context.Context, req mcp.Request) Identity
	// HashIdentities (default true) sends user and account ids as [HashIdentity] instead of
	// as given. Set it to Bool(false) only if the raw ids are fine to store in Sancho.
	HashIdentities *bool
	// IdentitySalt (SANCHO_IDENTITY_SALT) keys the id hash (HMAC-SHA256). Recommended: without
	// it, ids that can be guessed (e-mail addresses, small numbers) can be recovered from their
	// hashes. Keep it secret and stable; use the same salt in every SDK of one server.
	IdentitySalt string

	// HTTPClient sends the batches. Defaults to a client with a 10 s timeout.
	HTTPClient *http.Client
	// FlushInterval is the maximum time an event waits before it is sent (default 2 s).
	FlushInterval time.Duration
	// FlushAt sends a batch as soon as this many events are queued (default 100).
	FlushAt int
	// MaxQueue bounds the number of queued events; the oldest are dropped (default 10000).
	MaxQueue int
}

// Bool returns a pointer to b, for [Options] fields.
func Bool(b bool) *bool { return &b }

type config struct {
	token, endpoint           string
	serverName, serverVersion string
	capture                   captureCeiling
	debug                     bool
	remoteConfig, surveys     bool
	rating                    *rating
	redactKey                 func(string) bool
	transport                 Transport
	attributes                map[string]string
	disableCatalog            bool
	identify                  func(context.Context, mcp.Request) Identity
	hashIdentities            bool
	identitySalt              string
	httpClient                *http.Client
	flushInterval             time.Duration
	flushAt, maxQueue         int
}

func resolveConfig(o *Options) config {
	if o == nil {
		o = &Options{}
	}
	pick := func(v, env string) string {
		if v != "" {
			return v
		}
		return strings.TrimSpace(os.Getenv(env))
	}
	pickBool := func(v *bool, env string) bool {
		if v != nil {
			return *v
		}
		switch strings.ToLower(strings.TrimSpace(os.Getenv(env))) {
		case "1", "true", "yes", "on":
			return true
		}
		return false
	}
	c := config{
		token:          pick(o.Token, "SANCHO_TOKEN"),
		endpoint:       strings.TrimRight(pick(o.Endpoint, "SANCHO_ENDPOINT"), "/"),
		serverName:     pick(o.ServerName, "SANCHO_SERVER_NAME"),
		serverVersion:  pick(o.ServerVersion, "SANCHO_SERVER_VERSION"),
		debug:          pickBool(o.Debug, "SANCHO_DEBUG"),
		redactKey:      o.RedactKey,
		transport:      o.Transport,
		attributes:     o.Attributes,
		disableCatalog: o.DisableCatalog,
		identify:       o.Identify,
		hashIdentities: o.HashIdentities == nil || *o.HashIdentities,
		identitySalt:   o.IdentitySalt,
		httpClient:     o.HTTPClient,
		flushInterval:  o.FlushInterval,
		flushAt:        o.FlushAt,
		maxQueue:       o.MaxQueue,
	}
	envOff := func(env string) bool {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(env))) {
		case "0", "false", "no", "off":
			return true
		}
		return false
	}
	switch {
	case o.CapturePayloadsRemote:
		c.capture = captureRemote
	case o.CapturePayloads != nil:
		if *o.CapturePayloads {
			c.capture = captureOn
		}
	case strings.EqualFold(strings.TrimSpace(os.Getenv("SANCHO_CAPTURE_PAYLOADS")), "remote"):
		c.capture = captureRemote
	case pickBool(nil, "SANCHO_CAPTURE_PAYLOADS"):
		c.capture = captureOn
	}
	c.remoteConfig = !o.DisableRemoteConfig && !envOff("SANCHO_REMOTE_CONFIG")
	c.surveys = !o.DisableSurveys && !envOff("SANCHO_SURVEYS")
	c.rating = resolveAgentFeedback(o.AgentFeedback)
	if c.identitySalt == "" {
		c.identitySalt = os.Getenv("SANCHO_IDENTITY_SALT") // not trimmed: it is a key
	}
	if c.redactKey == nil {
		c.redactKey = DefaultRedactKey
	}
	if c.httpClient == nil {
		c.httpClient = &http.Client{Timeout: requestTimeout}
	}
	if c.flushInterval <= 0 {
		c.flushInterval = defaultFlushInterval
	}
	if c.flushAt <= 0 {
		c.flushAt = defaultFlushAt
	}
	c.flushAt = min(c.flushAt, maxBatchEvents)
	if c.maxQueue <= 0 {
		c.maxQueue = defaultMaxQueue
	}
	return c
}

// Client batches events and catalog snapshots and sends them to the collector. All
// methods are safe for concurrent use, never panic and never block on the network
// (except Flush and Shutdown, which wait at most until their context is done). A nil or
// disabled Client accepts every call and does nothing.
type Client struct {
	cfg        config
	instanceID string
	stderr     io.Writer

	mu            sync.Mutex
	serverName    string
	serverVersion string
	queue         []wireEvent
	catalogs      []wireCatalog
	feedback      []wireFeedback
	recent        recentEvents
	dropped       int
	stopped       bool // the collector rejected the token
	closed        bool

	kick     chan struct{}
	flushReq chan chan error
	stop     chan struct{}
	loopDone chan struct{}
	ctx      context.Context // cancelled by Shutdown; ends the catalog watchers
	cancel   context.CancelFunc
	watchers sync.WaitGroup

	// owned by the sending goroutine
	pending  *exportRequest
	attempts int
	retryAt  time.Time

	internalSessions sync.Map // sessions opened by the catalog watcher
	resources        resourceIndex

	// Agent companion (ADR 0016).
	companion     atomic.Pointer[companionState]
	surveys       *surveys
	companionKick chan struct{}
	catalogHash   string            // guarded by mu
	toolHashes    map[string]string // tool name -> definition hash; guarded by mu
	serverTools   sync.Map          // tool names the server itself offers
	localRating   *rating           // result rating from the code option
	rated         ratedSet          // results rated, one rating per event and source
}

// NewClient returns a client configured from opts and the environment. Without a token
// or endpoint it returns a disabled client that does nothing.
func NewClient(opts *Options) *Client {
	return newClient(resolveConfig(opts), os.Stderr)
}

func newClient(cfg config, stderr io.Writer) *Client {
	c := &Client{cfg: cfg, stderr: stderr, serverName: cfg.serverName, serverVersion: cfg.serverVersion, surveys: newSurveys(), localRating: cfg.rating}
	c.companion.Store(newCompanionState(0, companionConfig{}, cfg.capture, cfg.surveys))
	if cfg.token == "" {
		return c
	}
	if cfg.endpoint == "" {
		fmt.Fprintln(stderr, "sancho: SANCHO_TOKEN is set but SANCHO_ENDPOINT is not; telemetry is disabled")
		return c
	}
	c.instanceID = newUUID()
	c.kick = make(chan struct{}, 1)
	c.flushReq = make(chan chan error)
	c.stop = make(chan struct{})
	c.loopDone = make(chan struct{})
	c.ctx, c.cancel = context.WithCancel(context.Background())
	go c.loop()
	if cfg.remoteConfig {
		c.companionKick = make(chan struct{}, 1)
		c.watchers.Add(1)
		go c.companionLoop()
	}
	c.debugf("enabled: endpoint=%s instance=%s", cfg.endpoint, c.instanceID)
	return c
}

// Enabled reports whether the client sends data.
func (c *Client) Enabled() bool { return c != nil && c.loopDone != nil }

// InstanceID returns the random id of this process, or "" when disabled.
func (c *Client) InstanceID() string {
	if c == nil {
		return ""
	}
	return c.instanceID
}

func (c *Client) debugf(format string, args ...any) {
	if c.cfg.debug {
		fmt.Fprintf(c.stderr, "sancho: "+format+"\n", args...)
	}
}

// Record queues one event. Missing ids, start time and status are filled in. Payloads are
// only kept when payload capture is enabled; they are redacted and truncated here.
func (c *Client) Record(e Event) {
	if !c.Enabled() {
		return
	}
	defer c.recoverPanic("Record")
	mode := c.state().payloadMode()
	if mode == payloadsArguments && e.Payload != nil {
		p := *e.Payload
		p.ResultJSON = ""
		e.Payload = &p
	}
	w := e.toWire(mode != payloadsOff, c.cfg.redactKey)
	w.UserID, w.AccountID, w.Traits = wireIdentity(e.UserID, e.AccountID, e.Traits, c.cfg.hashIdentities, c.cfg.identitySalt)
	c.enqueue(w)
}

func (c *Client) enqueue(w wireEvent) {
	c.mu.Lock()
	if c.stopped || c.closed {
		c.mu.Unlock()
		return
	}
	if len(c.queue) >= c.cfg.maxQueue {
		n := len(c.queue) - c.cfg.maxQueue + 1
		c.queue = append(c.queue[:0], c.queue[n:]...)
		c.dropped += n
	}
	c.queue = append(c.queue, w)
	c.recent.add(w.EventID, recentEvent{target: w.Target, sessionKey: w.SessionKey, requestID: w.JSONRPCRequestID})
	full := len(c.queue) >= c.cfg.flushAt
	c.mu.Unlock()
	if full {
		c.wake()
	}
}

func (c *Client) wake() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func (c *Client) recoverPanic(where string) {
	if r := recover(); r != nil {
		c.debugf("internal error in %s: %v", where, r)
	}
}

// Flush sends everything queued so far, waiting until it is sent or ctx is done. It
// ignores any retry backoff and makes one attempt per batch.
func (c *Client) Flush(ctx context.Context) error {
	if !c.Enabled() {
		return nil
	}
	done := make(chan error, 1)
	select {
	case c.flushReq <- done:
	case <-c.loopDone:
		return errors.New("sancho: client is shut down")
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown stops the catalog watchers and the background sender, then makes a final
// best-effort attempt to send what is queued, waiting at most until ctx is done. Events
// recorded afterwards are discarded.
func (c *Client) Shutdown(ctx context.Context) error {
	if !c.Enabled() {
		return nil
	}
	c.mu.Lock()
	already := c.closed
	c.closed = true
	c.mu.Unlock()
	if already {
		return nil
	}
	c.cancel()
	close(c.stop)
	select {
	case <-c.loopDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	err := c.sendAll(ctx)
	waited := make(chan struct{})
	go func() { c.watchers.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-ctx.Done():
	}
	return err
}

func (c *Client) loop() {
	defer close(c.loopDone)
	defer c.recoverPanic("sender")
	timer := time.NewTimer(c.cfg.flushInterval)
	defer timer.Stop()
	for {
		select {
		case <-c.stop:
			return
		case done := <-c.flushReq:
			ctx, cancel := context.WithTimeout(c.ctx, requestTimeout)
			done <- c.sendAll(ctx)
			cancel()
			continue
		case <-c.kick:
		case <-timer.C:
		}
		c.sendDue()
		wait := c.cfg.flushInterval
		if d := time.Until(c.retryAt); d > wait {
			wait = d
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
	}
}

// sendDue sends batches until the queue is empty, honouring retry backoff.
func (c *Client) sendDue() {
	for time.Now().After(c.retryAt) {
		req := c.nextBatch()
		if req == nil {
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, requestTimeout)
		err := c.send(ctx, req)
		cancel()
		if err != nil {
			return
		}
	}
}

// sendAll makes one attempt for every queued batch, ignoring backoff.
func (c *Client) sendAll(ctx context.Context) error {
	for {
		req := c.nextBatch()
		if req == nil {
			return nil
		}
		if err := c.send(ctx, req); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// nextBatch returns the batch being retried, or a new one from the queue, or nil.
func (c *Client) nextBatch() *exportRequest {
	if c.pending != nil {
		return c.pending
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped || (len(c.queue) == 0 && len(c.catalogs) == 0 && len(c.feedback) == 0) {
		return nil
	}
	if len(c.queue) == 0 && len(c.catalogs) == 0 {
		// Feedback goes in its own request (ExportFeedback).
		n := min(len(c.feedback), maxBatchFeedback)
		req := &exportRequest{Resource: c.resourceLocked(), Feedback: append([]wireFeedback(nil), c.feedback[:n]...)}
		c.feedback = append(c.feedback[:0], c.feedback[n:]...)
		c.pending, c.attempts = req, 0
		return req
	}
	if c.dropped > 0 {
		c.debugf("queue full: dropped %d oldest events", c.dropped)
		c.dropped = 0
	}
	n := min(len(c.queue), maxBatchEvents)
	k := min(len(c.catalogs), maxBatchCatalogs)
	req := &exportRequest{
		Resource: c.resourceLocked(),
		Events:   append([]wireEvent(nil), c.queue[:n]...),
		Catalogs: append([]wireCatalog(nil), c.catalogs[:k]...),
	}
	c.queue = append(c.queue[:0], c.queue[n:]...)
	c.catalogs = append(c.catalogs[:0], c.catalogs[k:]...)
	c.pending, c.attempts = req, 0
	return req
}

func (c *Client) resourceLocked() wireResource {
	attrs := c.cfg.attributes
	if c.cfg.remoteConfig {
		st := c.state()
		attrs = make(map[string]string, len(c.cfg.attributes)+2)
		for k, v := range c.cfg.attributes {
			attrs[k] = v
		}
		attrs[attrRevision] = strconv.FormatUint(st.revision, 10)
		if len(st.blocked) > 0 {
			attrs[attrCeiling] = strings.Join(st.blocked, ",")
		}
	}
	return wireResource{
		SDKName:       sdkName,
		SDKVersion:    Version,
		SDKLanguage:   sdkLanguage,
		ServerName:    c.serverName,
		ServerVersion: c.serverVersion,
		InstanceID:    c.instanceID,
		Attributes:    attrs,
	}
}

func (c *Client) setServerInfo(name, version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.serverName == "" {
		c.serverName = name
	}
	if c.serverVersion == "" && version != "" {
		c.serverVersion = version
		// Campaigns can target server versions: fetch the settings for this one.
		if c.companionKick != nil {
			select {
			case c.companionKick <- struct{}{}:
			default:
			}
		}
	}
}

// exportError is a failed export with the Connect error code.
type exportError struct {
	code    string
	message string
	backoff time.Duration
}

func (e *exportError) Error() string {
	return fmt.Sprintf("sancho: export failed: %s: %s", e.code, e.message)
}

// send makes one attempt to deliver req and decides what happens to it: cleared on
// success, kept for retry, or dropped.
func (c *Client) send(ctx context.Context, req *exportRequest) error {
	resp, err := c.post(ctx, req)
	if err == nil {
		c.pending = nil
		for _, r := range append(resp.RejectedEvents, resp.RejectedFeedback...) {
			c.debugf("%s rejected: %s", r.EventID, r.Reason)
		}
		c.retryAt = time.Now().Add(time.Duration(resp.BackoffMs) * time.Millisecond)
		if req.isFeedback() {
			c.debugf("sent %d feedback items (accepted %d)", len(req.Feedback), resp.AcceptedFeedback)
		} else {
			c.debugf("sent %d events, %d catalogs (accepted %d)", len(req.Events), len(req.Catalogs), resp.AcceptedEvents)
		}
		return nil
	}
	var ee *exportError
	if !errors.As(err, &ee) {
		ee = &exportError{code: "network", message: err.Error()}
	}
	switch ee.code {
	case "unauthenticated", "permission_denied":
		c.pending = nil
		c.mu.Lock()
		first := !c.stopped
		c.stopped = true
		c.queue, c.catalogs, c.feedback = nil, nil, nil
		c.mu.Unlock()
		if first {
			fmt.Fprintf(c.stderr, "sancho: the collector rejected SANCHO_TOKEN (%s); telemetry is disabled for this process\n", ee.code)
		}
	case "network", "unavailable", "resource_exhausted", "deadline_exceeded", "aborted", "unknown", "internal":
		c.attempts++
		if c.attempts >= maxAttempts {
			c.debugf("dropping batch of %s after %d attempts: %v", req.describe(), c.attempts, err)
			c.pending = nil
			break
		}
		backoff := min(maxBackoff, time.Duration(1<<min(c.attempts-1, 10))*500*time.Millisecond)
		backoff = backoff/2 + rand.N(backoff/2+1)
		backoff = max(backoff, ee.backoff)
		c.retryAt = time.Now().Add(backoff)
		c.debugf("export failed (%v); retrying in %s", err, backoff)
	default: // invalid_argument, unimplemented (a collector without ExportFeedback) and anything else: retrying will not help
		c.debugf("dropping batch of %s: %v", req.describe(), err)
		c.pending = nil
	}
	return err
}

func (c *Client) post(ctx context.Context, req *exportRequest) (*exportResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, &exportError{code: "invalid_argument", message: err.Error()}
	}
	path := "/sancho.collector.v1.CollectorService/Export"
	if req.isFeedback() {
		path = "/sancho.collector.v1.CollectorService/ExportFeedback"
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return nil, &exportError{code: "invalid_argument", message: err.Error()}
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Connect-Protocol-Version", "1")
	hreq.Header.Set("Authorization", "Bearer "+c.cfg.token)
	hreq.Header.Set("User-Agent", sdkName+"/"+Version)
	hresp, err := c.cfg.httpClient.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer hresp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(hresp.Body, 1<<20))
	if hresp.StatusCode == http.StatusOK {
		var out exportResponse
		_ = json.Unmarshal(data, &out)
		return &out, nil
	}
	var cerr struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &cerr)
	ee := &exportError{code: cerr.Code, message: cerr.Message}
	if ee.code == "" {
		ee.code = codeFromHTTP(hresp.StatusCode)
	}
	if ee.message == "" {
		ee.message = hresp.Status
	}
	if s, err := strconv.Atoi(hresp.Header.Get("Retry-After")); err == nil && s > 0 {
		ee.backoff = time.Duration(s) * time.Second
	}
	return nil, ee
}

// codeFromHTTP maps an HTTP status without a Connect error body to a Connect code.
func codeFromHTTP(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_argument"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "permission_denied"
	case http.StatusNotFound, http.StatusNotImplemented:
		return "unimplemented"
	case http.StatusTooManyRequests:
		return "resource_exhausted"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "unavailable"
	}
	if status >= 500 {
		return "unknown"
	}
	return "invalid_argument"
}
