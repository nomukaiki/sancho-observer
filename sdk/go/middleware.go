package sancho

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Instrument creates a [Client] from opts and the environment and attaches it to server
// (see [Client.Attach]). Call Shutdown on the result when the server stops:
//
//	defer sancho.Instrument(server, nil).Shutdown(context.Background())
//
// Without SANCHO_TOKEN (or Options.Token) it changes nothing and returns a disabled client.
func Instrument(server *mcp.Server, opts *Options) *Client {
	c := NewClient(opts)
	c.Attach(server)
	return c
}

// Attach adds the client's middleware to server and, unless Options.DisableCatalog is
// set, starts watching the server's catalog. The catalog watcher connects one in-process
// client session to the server (named "sancho-catalog"); its requests are not recorded.
//
// Attach each server once. Programs that create a server per HTTP request should share
// one Client and add only [Client.Middleware] to each server, recording the catalog with
// [Client.RecordCatalog] if needed.
func (c *Client) Attach(server *mcp.Server) {
	if !c.Enabled() || server == nil {
		return
	}
	defer c.recoverPanic("Attach")
	server.AddReceivingMiddleware(c.Middleware())
	if c.cfg.disableCatalog {
		return
	}
	c.mu.Lock()
	closed := c.closed
	if !closed {
		c.watchers.Add(1)
	}
	c.mu.Unlock()
	if !closed {
		go c.watchCatalog(server)
	}
}

// Middleware returns a receiving middleware that records one event per request. It
// returns handlers unchanged when the client is disabled.
func (c *Client) Middleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		if !c.Enabled() {
			return next
		}
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if strings.HasPrefix(method, "notifications/") || c.isInternal(req) {
				return next(ctx, method, req)
			}
			if method == "tools/call" {
				if res, ok := c.answerFeedbackTool(req); ok {
					return res, nil
				}
			}
			start := time.Now()
			ctx, ids := withIdentityHolder(ctx)
			eventID := newUUID()
			res, err := next(context.WithValue(ctx, eventIDKey{}, eventID), method, req)
			var survey string
			if err == nil {
				res, survey = c.companionResult(method, req, res, eventID)
			}
			if c.state().callsOnly() && !callMethods[method] {
				return res, err
			}
			c.observe(ctx, eventID, method, req, res, err, start, time.Since(start), ids, survey)
			return res, err
		}
	}
}

func (c *Client) isInternal(req mcp.Request) (internal bool) {
	defer func() {
		if recover() != nil {
			internal = false
		}
	}()
	if req == nil {
		return false
	}
	s := req.GetSession()
	if s == nil {
		return false
	}
	_, ok := c.internalSessions.Load(s)
	return ok
}

// requestInfo is implemented by *mcp.ServerRequest[P] for every P.
type requestInfo interface {
	ClientInfo() *mcp.Implementation
	ProtocolVersion() string
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

// Approximate JSON-RPC envelope sizes around params and result: the SDK does not expose
// the raw messages, so sizes are measured by re-encoding.
const (
	requestEnvelope  = len(`{"jsonrpc":"2.0","id":1,"method":"","params":}`)
	responseEnvelope = len(`{"jsonrpc":"2.0","id":1,"result":}`)
)

// callMethods are the methods recorded when the settings limit recording to calls.
var callMethods = map[string]bool{"tools/call": true, "prompts/get": true, "resources/read": true}

func (c *Client) observe(ctx context.Context, eventID, method string, req mcp.Request, res mcp.Result, err error, start time.Time, d time.Duration, ids *identityHolder, survey string) {
	defer c.recoverPanic("middleware")
	st := c.state()
	e := Event{EventID: eventID, StartTime: start, Duration: d, Method: method, Transport: c.cfg.transport}
	if st.identities() {
		id := mergeIdentity(c.resolveIdentity(ctx, req), ids.get())
		e.UserID, e.AccountID, e.Traits = id.UserID, id.AccountID, id.Traits
	}
	if survey != "" {
		e.Attributes = map[string]string{attrSurvey: survey}
	}

	var params mcp.Params
	if req != nil && !isNil(req.GetParams()) {
		params = req.GetParams()
	}
	var meta map[string]any
	if params != nil {
		meta = params.GetMeta()
	}

	if ri, ok := req.(requestInfo); ok && !isNil(req) {
		if ci := ri.ClientInfo(); ci != nil {
			e.Client = ClientInfo{Name: ci.Name, Version: ci.Version, Title: ci.Title}
		}
		e.ProtocolVersion = ri.ProtocolVersion()
	}
	if init, ok := params.(*mcp.InitializeParams); ok {
		if e.ProtocolVersion == "" {
			e.ProtocolVersion = init.ProtocolVersion
		}
		if e.Client == (ClientInfo{}) && init.ClientInfo != nil {
			e.Client = ClientInfo{Name: init.ClientInfo.Name, Version: init.ClientInfo.Version, Title: init.ClientInfo.Title}
		}
	}

	if st.clientCapabilities() {
		e.ClientCapabilities = clientCapabilities(req, params, meta)
	}

	if tp, ok := meta["traceparent"].(string); ok {
		e.TraceID, e.ParentSpanID = parseTraceparent(tp)
	}

	// Target and the arguments that are captured.
	var args json.RawMessage
	switch p := params.(type) {
	case *mcp.CallToolParamsRaw:
		e.Target, args = p.Name, p.Arguments
	case *mcp.CallToolParams:
		e.Target = p.Name
		args, _ = json.Marshal(p.Arguments)
	case *mcp.GetPromptParams:
		e.Target = p.Name
		args, _ = json.Marshal(p.Arguments)
	case *mcp.ReadResourceParams:
		e.Target = c.resources.target(p.URI)
	}

	// Session key and transport.
	if !isNil(req) {
		if extra := req.GetExtra(); extra != nil && extra.Header != nil {
			if e.Transport == "" {
				e.Transport = TransportStreamableHTTP
			}
			e.SessionKey = extra.Header.Get("Mcp-Session-Id")
			// Lets the collector identify the client when the request does not (stateless HTTP).
			e.UserAgent = extra.Header.Get("User-Agent")
		}
		if e.SessionKey == "" {
			if s, ok := req.GetSession().(interface{ ID() string }); ok && !isNil(s) {
				e.SessionKey = s.ID()
			}
		}
	}
	if e.Transport == "" {
		e.Transport = TransportStdio
	}
	if e.SessionKey == "" && e.Transport == TransportStdio {
		// One stdio connection per process: the process is the session.
		e.SessionKey = c.instanceID
	}

	// Sizes.
	var paramsJSON []byte
	if params != nil {
		paramsJSON, _ = json.Marshal(params)
	}
	e.RequestBytes = requestEnvelope + len(method) + max(len(paramsJSON), 2)
	if params != nil && args == nil {
		args = paramsJSON
	}

	// Status and result.
	var resultJSON []byte
	switch {
	case err != nil:
		e.Status = StatusProtocolError
		var werr *jsonrpc.Error
		if errors.As(err, &werr) {
			code := int32(werr.Code)
			e.ErrorCode = &code
			if len(werr.Data) > 0 {
				resultJSON = werr.Data
			}
		} else {
			code := int32(0)
			e.ErrorCode = &code
		}
		if errors.Is(err, context.Canceled) || (ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled)) {
			e.Status, e.ErrorCode = StatusCancelled, nil
		}
		e.ErrorMessage = err.Error()
		e.ResponseBytes = len(`{"jsonrpc":"2.0","id":1,"error":{"code":0,"message":""}}`) + len(e.ErrorMessage) + len(resultJSON)
	case !isNil(res):
		resultJSON, _ = json.Marshal(res)
		e.ResponseBytes = responseEnvelope + len(resultJSON)
		switch r := res.(type) {
		case *mcp.CallToolResult:
			if r.NeedsInput() {
				e.Status = StatusInputRequired
			} else if r.IsError {
				e.Status = StatusToolError
				e.ErrorMessage = contentText(r.Content)
			}
		case *mcp.GetPromptResult:
			if r.NeedsInput() {
				e.Status = StatusInputRequired
			}
		case *mcp.ReadResourceResult:
			if r.NeedsInput() {
				e.Status = StatusInputRequired
			}
		case *mcp.InitializeResult:
			if r.ServerInfo != nil {
				c.setServerInfo(r.ServerInfo.Name, r.ServerInfo.Version)
			}
		}
	default:
		e.ResponseBytes = responseEnvelope + 2
	}

	switch st.payloadMode() {
	case payloadsAll:
		e.Payload = &Payload{ArgumentsJSON: string(args), ResultJSON: string(resultJSON)}
	case payloadsArguments:
		e.Payload = &Payload{ArgumentsJSON: string(args)}
	}
	c.Record(e)
}

// clientCapabilities returns the request's client capability keys: from _meta
// (2026-07-28), else the session's initialize (via the go-sdk), else nil (unknown).
func clientCapabilities(req mcp.Request, params mcp.Params, meta map[string]any) []string {
	if raw, ok := meta[metaClientCaps].(map[string]any); ok {
		keys := CapabilityKeys(raw)
		if keys == nil {
			keys = []string{}
		}
		return keys
	}
	if cc, ok := req.(interface {
		ClientCapabilities() *mcp.ClientCapabilities
	}); ok && !isNil(req) {
		if caps := cc.ClientCapabilities(); caps != nil {
			return typedCapabilityKeys(caps)
		}
	}
	if init, ok := params.(*mcp.InitializeParams); ok && init.Capabilities != nil {
		return typedCapabilityKeys(init.Capabilities)
	}
	return nil
}

func contentText(content []mcp.Content) string {
	var b strings.Builder
	for _, ct := range content {
		if t, ok := ct.(*mcp.TextContent); ok && t != nil {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(t.Text)
			if b.Len() > maxErrorMessage {
				break
			}
		}
	}
	return b.String()
}

// parseTraceparent returns the trace id and parent span id of a W3C traceparent header
// ("00-<32 hex>-<16 hex>-<2 hex>"), or empty strings when it is malformed.
func parseTraceparent(tp string) (traceID, parentSpanID string) {
	parts := strings.Split(strings.TrimSpace(tp), "-")
	if len(parts) < 4 || len(parts[0]) != 2 || parts[0] == "ff" || len(parts[1]) != 32 || len(parts[2]) != 16 {
		return "", ""
	}
	if !isHex(parts[1]) || !isHex(parts[2]) || strings.Trim(parts[1], "0") == "" || strings.Trim(parts[2], "0") == "" {
		return "", ""
	}
	return strings.ToLower(parts[1]), strings.ToLower(parts[2])
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}
