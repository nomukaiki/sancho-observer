package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Options configures a Server.
type Options struct {
	Info         Implementation
	Instructions string
	Tools        []Tool
	// Resources are served by resources/list and resources/read (static contents).
	Resources []Resource
	// Prompts are served by prompts/list and prompts/get.
	Prompts []Prompt
	// Extensions is advertised as capabilities.extensions, for example
	// {UIExtension: {"mimeTypes": [UIMimeType]}} when serving MCP Apps.
	Extensions map[string]any

	// AllowedOrigins are the browser origins (scheme://host[:port]) accepted in the
	// Origin header. Requests without Origin (non-browser clients) are always accepted;
	// requests with any other Origin get 403 (DNS-rebinding protection).
	AllowedOrigins []string

	// Scopes returns the scopes granted to the caller of ctx. Nil means scopes are not
	// enforced. A tool with a Scope the caller lacks answers 403 insufficient_scope.
	Scopes func(ctx context.Context) []string
	// ResourceMetadataURL goes in WWW-Authenticate challenges (RFC 9728).
	ResourceMetadataURL string

	// ToolTimeout bounds each tools/call. 0 means 60s.
	ToolTimeout time.Duration
	// MaxBodyBytes bounds a request body. 0 means 1 MiB.
	MaxBodyBytes int64
	Logger       *slog.Logger
	// Observer, when set, is told about the server and every request it answers.
	Observer Observer
}

// Server is an http.Handler for the MCP endpoint.
type Server struct {
	o         Options
	tools     map[string]*Tool
	list      []ToolInfo
	resources map[string]*Resource
	rlist     []resourceJSON
	prompts   map[string]*Prompt
	plist     []promptJSON
	log       *slog.Logger
}

type promptJSON struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

// NewServer validates the tools and returns the handler.
func NewServer(o Options) (*Server, error) {
	if o.Info.Name == "" || o.Info.Version == "" {
		return nil, errors.New("mcp: Info.Name and Info.Version are required")
	}
	if o.ToolTimeout <= 0 {
		o.ToolTimeout = 60 * time.Second
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = 1 << 20
	}
	s := &Server{o: o, tools: map[string]*Tool{}, resources: map[string]*Resource{}, prompts: map[string]*Prompt{}, log: o.Logger}
	if s.log == nil {
		s.log = slog.Default()
	}
	for i := range o.Tools {
		t := &o.Tools[i]
		if t.Name == "" || t.Handler == nil {
			return nil, fmt.Errorf("mcp: tool %d needs a name and a handler", i)
		}
		if _, dup := s.tools[t.Name]; dup {
			return nil, fmt.Errorf("mcp: duplicate tool %q", t.Name)
		}
		schema := t.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object", "additionalProperties": false}
		}
		s.tools[t.Name] = t
		s.list = append(s.list, ToolInfo{
			Name: t.Name, Title: t.Title, Description: t.Description,
			InputSchema: schema, OutputSchema: t.OutputSchema, Annotations: t.Annotations, Meta: t.Meta,
		})
	}
	for i := range o.Resources {
		r := &o.Resources[i]
		if r.URI == "" || r.Name == "" {
			return nil, fmt.Errorf("mcp: resource %d needs a uri and a name", i)
		}
		if _, dup := s.resources[r.URI]; dup {
			return nil, fmt.Errorf("mcp: duplicate resource %q", r.URI)
		}
		s.resources[r.URI] = r
		s.rlist = append(s.rlist, resourceJSON{URI: r.URI, Name: r.Name, Title: r.Title, Description: r.Description,
			MimeType: r.MimeType, Size: len(r.Text), Meta: r.Meta})
	}
	slices.SortFunc(s.rlist, func(a, b resourceJSON) int { return strings.Compare(a.URI, b.URI) })
	for i := range o.Prompts {
		p := &o.Prompts[i]
		if p.Name == "" || p.Handler == nil {
			return nil, fmt.Errorf("mcp: prompt %d needs a name and a handler", i)
		}
		if _, dup := s.prompts[p.Name]; dup {
			return nil, fmt.Errorf("mcp: duplicate prompt %q", p.Name)
		}
		s.prompts[p.Name] = p
		s.plist = append(s.plist, promptJSON{Name: p.Name, Title: p.Title, Description: p.Description, Arguments: p.Arguments})
	}
	slices.SortFunc(s.plist, func(a, b promptJSON) int { return strings.Compare(a.Name, b.Name) })
	// Deterministic order (2026-07-28 recommends it).
	slices.SortFunc(s.list, func(a, b ToolInfo) int { return strings.Compare(a.Name, b.Name) })
	if o.Observer != nil {
		s.safely("Started", func() { o.Observer.Started(o.Info, slices.Clone(s.list)) })
	}
	return s, nil
}

// call is one request being served.
type call struct {
	w       http.ResponseWriter
	r       *http.Request
	req     rpcRequest
	modern  bool
	version string
	client  ClientInfo

	// Outcome, for Options.Observer.
	tool        string
	traceparent string
	errCode     int
	errMsg      string
	toolErr     bool
	timedOut    bool
	cancelled   bool
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// No GET stream (removed in 2026-07-28, optional before) and no sessions to DELETE.
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if o := r.Header.Get("Origin"); o != "" && !slices.Contains(s.o.AllowedOrigins, o) {
		writeJSON(w, http.StatusForbidden, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{Code: CodeInvalidRequest, Message: "origin not allowed"}})
		return
	}
	start := time.Now()
	var cw *countingWriter
	if s.o.Observer != nil {
		cw = &countingWriter{ResponseWriter: w}
		w = cw
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.o.MaxBodyBytes))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, errResponse(nil, CodeInvalidRequest, "request body too large", nil))
		return
	}
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '[' {
		writeJSON(w, http.StatusBadRequest, errResponse(nil, CodeInvalidRequest, "JSON-RPC batches are not supported", nil))
		return
	}
	c := &call{w: w, r: r}
	if err := json.Unmarshal(body, &c.req); err != nil {
		writeJSON(w, http.StatusBadRequest, errResponse(nil, CodeParseError, "invalid JSON", nil))
		return
	}
	if c.req.JSONRPC != "2.0" || c.req.Method == "" {
		writeJSON(w, http.StatusBadRequest, errResponse(c.req.ID, CodeInvalidRequest, "not a JSON-RPC 2.0 request", nil))
		return
	}
	if cw != nil && !c.req.isNotification() {
		defer s.observe(c, cw, start, len(body))
	}
	if status, e := s.negotiate(c); e != nil {
		c.errCode, c.errMsg = e.Code, e.Message
		writeJSON(w, status, rpcResponse{JSONRPC: "2.0", ID: idOrNull(c.req.ID), Error: e})
		return
	}
	if c.req.isNotification() {
		// notifications/initialized, notifications/cancelled, …: nothing to do statelessly.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.dispatch(c)
}

// negotiate decides the protocol era and validates version headers and _meta.
func (s *Server) negotiate(c *call) (int, *rpcError) {
	var bp baseParams
	if len(c.req.Params) > 0 {
		if err := json.Unmarshal(c.req.Params, &bp); err != nil {
			return http.StatusBadRequest, &rpcError{Code: CodeInvalidParams, Message: "params must be an object"}
		}
	}
	header := c.r.Header.Get("MCP-Protocol-Version")
	metaVersion := ""
	if bp.Meta != nil {
		metaVersion = bp.Meta.ProtocolVersion
		c.traceparent = bp.Meta.Traceparent
		if bp.Meta.ClientInfo != nil {
			c.client = *bp.Meta.ClientInfo
		}
	}
	unsupported := func(v string) (int, *rpcError) {
		return http.StatusBadRequest, &rpcError{Code: CodeUnsupportedVersion, Message: "Unsupported protocol version",
			Data: map[string]any{"supported": SupportedVersions, "requested": v}}
	}

	switch {
	case c.req.Method == "initialize":
		c.version = Version20251125 // refined in initialize
		return 0, nil
	case metaVersion != "" || header == Version20260728:
		if metaVersion == "" {
			return http.StatusBadRequest, &rpcError{Code: CodeInvalidParams, Message: "missing _meta[\"" + MetaProtocolVersion + "\"]"}
		}
		if metaVersion != Version20260728 {
			return unsupported(metaVersion)
		}
		if header != metaVersion {
			return http.StatusBadRequest, mismatch("MCP-Protocol-Version", header, metaVersion)
		}
		if m := decodeHeader(c.r.Header.Get("Mcp-Method")); m != c.req.Method {
			return http.StatusBadRequest, mismatch("Mcp-Method", m, c.req.Method)
		}
		if c.req.Method == "tools/call" {
			var p callParams
			_ = json.Unmarshal(c.req.Params, &p)
			if n := decodeHeader(c.r.Header.Get("Mcp-Name")); n != p.Name {
				return http.StatusBadRequest, mismatch("Mcp-Name", n, p.Name)
			}
		}
		if c.req.Method == "prompts/get" {
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(c.req.Params, &p)
			if n := decodeHeader(c.r.Header.Get("Mcp-Name")); n != "" && n != p.Name {
				return http.StatusBadRequest, mismatch("Mcp-Name", n, p.Name)
			}
		}
		if c.req.Method == "resources/read" {
			var p struct {
				URI string `json:"uri"`
			}
			_ = json.Unmarshal(c.req.Params, &p)
			if n := decodeHeader(c.r.Header.Get("Mcp-Name")); n != "" && n != p.URI {
				return http.StatusBadRequest, mismatch("Mcp-Name", n, p.URI)
			}
		}
		c.modern, c.version = true, metaVersion
		return 0, nil
	case header != "":
		if !slices.Contains(LegacyVersions, header) {
			return unsupported(header)
		}
		c.version = header
		return 0, nil
	default:
		// 2025-03-26 clients send no version header after initialize.
		c.version = Version20250326
		return 0, nil
	}
}

func mismatch(name, got, want string) *rpcError {
	if got == "" {
		return &rpcError{Code: CodeHeaderMismatch, Message: "Header mismatch: missing required " + name + " header"}
	}
	return &rpcError{Code: CodeHeaderMismatch, Message: fmt.Sprintf("Header mismatch: %s header value %q does not match body value %q", name, got, want)}
}

// decodeHeader decodes the =?base64?…?= sentinel used for non-ASCII header values.
func decodeHeader(v string) string {
	if strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?=") && len(v) >= len("=?base64??=") {
		if b, err := base64.StdEncoding.DecodeString(v[len("=?base64?") : len(v)-2]); err == nil {
			return string(b)
		}
	}
	return v
}

func (s *Server) dispatch(c *call) {
	switch c.req.Method {
	case "initialize":
		s.initialize(c)
	case "server/discover":
		s.reply(c, map[string]any{
			"supportedVersions": SupportedVersions,
			"capabilities":      s.capabilities(),
			"instructions":      s.o.Instructions,
			"ttlMs":             3600000,
			"cacheScope":        "public",
		})
	case "ping":
		s.reply(c, map[string]any{})
	case "tools/list":
		res := map[string]any{"tools": s.list}
		if c.modern {
			res["ttlMs"] = 300000
			res["cacheScope"] = "public"
		}
		s.reply(c, res)
	case "tools/call":
		s.callTool(c)
	case "resources/list", "resources/templates/list", "resources/read":
		if len(s.rlist) == 0 {
			s.unknownMethod(c)
			return
		}
		s.serveResources(c)
	case "prompts/list":
		if len(s.plist) == 0 {
			s.unknownMethod(c)
			return
		}
		res := map[string]any{"prompts": s.plist}
		if c.modern {
			res["ttlMs"] = 300000
			res["cacheScope"] = "public"
		}
		s.reply(c, res)
	case "prompts/get":
		if len(s.plist) == 0 {
			s.unknownMethod(c)
			return
		}
		s.getPrompt(c)
	default:
		s.unknownMethod(c)
	}
}

func (s *Server) unknownMethod(c *call) {
	status := http.StatusOK
	if c.modern {
		status = http.StatusNotFound
	}
	s.fail(c, status, CodeMethodNotFound, "method not found: "+c.req.Method, nil)
}

func (s *Server) serveResources(c *call) {
	switch c.req.Method {
	case "resources/list":
		res := map[string]any{"resources": s.rlist}
		if c.modern {
			res["ttlMs"] = 300000
			res["cacheScope"] = "public"
		}
		s.reply(c, res)
	case "resources/templates/list":
		s.reply(c, map[string]any{"resourceTemplates": []any{}})
	case "resources/read":
		s.readResource(c)
	}
}

func (s *Server) capabilities() map[string]any {
	caps := map[string]any{"tools": map[string]any{"listChanged": false}}
	if len(s.rlist) > 0 {
		caps["resources"] = map[string]any{"listChanged": false, "subscribe": false}
	}
	if len(s.plist) > 0 {
		caps["prompts"] = map[string]any{"listChanged": false}
	}
	if len(s.o.Extensions) > 0 {
		caps["extensions"] = s.o.Extensions
	}
	return caps
}

// CodeResourceNotFound is returned by resources/read for an unknown URI.
const CodeResourceNotFound = -32002

func (s *Server) readResource(c *call) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(c.req.Params, &p); err != nil || p.URI == "" {
		s.fail(c, http.StatusOK, CodeInvalidParams, "resources/read needs params.uri", nil)
		return
	}
	r, ok := s.resources[p.URI]
	if !ok {
		s.fail(c, http.StatusOK, CodeResourceNotFound, "resource not found", map[string]any{"uri": p.URI})
		return
	}
	s.reply(c, map[string]any{"contents": []resourceContents{{URI: r.URI, MimeType: r.MimeType, Text: r.Text, Meta: r.Meta}}})
}

func (s *Server) initialize(c *call) {
	var p initializeParams
	if err := json.Unmarshal(c.req.Params, &p); err != nil {
		s.fail(c, http.StatusOK, CodeInvalidParams, "invalid initialize params", nil)
		return
	}
	c.client = p.ClientInfo
	version := LegacyVersions[0]
	if slices.Contains(LegacyVersions, p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	c.version = version
	s.log.Debug("mcp initialize", "client", p.ClientInfo.Name, "client_version", p.ClientInfo.Version, "requested", p.ProtocolVersion, "version", version)
	writeJSON(c.w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: c.req.ID, Result: map[string]any{
		"protocolVersion": version,
		"capabilities":    s.capabilities(),
		"serverInfo":      s.o.Info,
		"instructions":    s.o.Instructions,
	}})
}

func (s *Server) granted(ctx context.Context, scope string) bool {
	if scope == "" || s.o.Scopes == nil {
		return true
	}
	return slices.Contains(s.o.Scopes(ctx), scope)
}

func (s *Server) callTool(c *call) {
	var p callParams
	if err := json.Unmarshal(c.req.Params, &p); err != nil || p.Name == "" {
		s.fail(c, http.StatusOK, CodeInvalidParams, "tools/call needs params.name", nil)
		return
	}
	c.tool = p.Name
	t, ok := s.tools[p.Name]
	if !ok {
		s.fail(c, http.StatusOK, CodeInvalidParams, "unknown tool: "+p.Name, nil)
		return
	}
	ctx := c.r.Context()
	if !s.granted(ctx, t.Scope) {
		// Step-up: tell the client which scope to request (MCP authorization, RFC 6750).
		ch := fmt.Sprintf(`Bearer error="insufficient_scope", scope=%q, error_description="this tool needs the %s scope"`, t.Scope, t.Scope)
		if s.o.ResourceMetadataURL != "" {
			ch += fmt.Sprintf(`, resource_metadata=%q`, s.o.ResourceMetadataURL)
		}
		c.w.Header().Set("WWW-Authenticate", ch)
		s.fail(c, http.StatusForbidden, CodeInvalidRequest, "insufficient scope: "+t.Scope, nil)
		return
	}
	args := p.Arguments
	if len(bytes.TrimSpace(args)) == 0 || string(bytes.TrimSpace(args)) == "null" {
		args = json.RawMessage("{}")
	}
	ctx = context.WithValue(ctx, requestInfoKey{}, RequestInfo{ProtocolVersion: c.version, Client: c.client, Method: c.req.Method, Tool: t.Name})
	ctx, cancel := context.WithTimeout(ctx, s.o.ToolTimeout)
	defer cancel()

	start := time.Now()
	out, err := s.run(ctx, t, args)
	log := s.log.With("tool", t.Name, "client", c.client.Name, "duration_ms", time.Since(start).Milliseconds())
	if err != nil {
		switch {
		case c.r.Context().Err() != nil:
			c.cancelled = true
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			c.timedOut = true
		}
		msg := "internal error"
		if te, ok := AsToolError(err); ok {
			msg = te.Message
			log.Debug("mcp tool error", "err", err)
		} else {
			log.Error("mcp tool failed", "err", err)
		}
		c.toolErr, c.errMsg = true, msg
		s.reply(c, map[string]any{"content": []textContent{{Type: "text", Text: msg}}, "isError": true})
		return
	}
	log.Debug("mcp tool call")
	var text string
	var meta map[string]any
	if r, ok := out.(*Result); ok {
		out, text, meta = r.Structured, r.Text, r.Meta
	}
	b, err := json.Marshal(out)
	if err != nil {
		log.Error("mcp tool result", "err", err)
		c.toolErr, c.errMsg = true, "internal error"
		s.reply(c, map[string]any{"content": []textContent{{Type: "text", Text: "internal error"}}, "isError": true})
		return
	}
	if text == "" {
		text = string(b)
	}
	res := map[string]any{
		"content":           []textContent{{Type: "text", Text: text}},
		"structuredContent": json.RawMessage(b),
		"isError":           false,
	}
	if len(meta) > 0 {
		res["_meta"] = meta
	}
	s.reply(c, res)
}

func (s *Server) getPrompt(c *call) {
	var p struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if err := json.Unmarshal(c.req.Params, &p); err != nil || p.Name == "" {
		s.fail(c, http.StatusOK, CodeInvalidParams, "prompts/get needs params.name and string arguments", nil)
		return
	}
	c.tool = p.Name
	pr, ok := s.prompts[p.Name]
	if !ok {
		s.fail(c, http.StatusOK, CodeInvalidParams, "unknown prompt: "+p.Name, nil)
		return
	}
	for _, a := range pr.Arguments {
		if a.Required && strings.TrimSpace(p.Arguments[a.Name]) == "" {
			s.fail(c, http.StatusOK, CodeInvalidParams, "missing required argument: "+a.Name, nil)
			return
		}
	}
	ctx := c.r.Context()
	if !s.granted(ctx, pr.Scope) {
		s.fail(c, http.StatusForbidden, CodeInvalidRequest, "insufficient scope: "+pr.Scope, nil)
		return
	}
	ctx = context.WithValue(ctx, requestInfoKey{}, RequestInfo{ProtocolVersion: c.version, Client: c.client, Method: c.req.Method, Tool: pr.Name})
	ctx, cancel := context.WithTimeout(ctx, s.o.ToolTimeout)
	defer cancel()
	res, err := func() (res *PromptResult, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic in prompt %s: %v", pr.Name, r)
			}
		}()
		return pr.Handler(ctx, p.Arguments)
	}()
	if err != nil {
		if te, ok := AsToolError(err); ok {
			c.errMsg = te.Message
			s.fail(c, http.StatusOK, CodeInvalidParams, te.Message, nil)
			return
		}
		s.log.Error("mcp prompt failed", "prompt", pr.Name, "err", err)
		s.fail(c, http.StatusOK, CodeInternalError, "internal error", nil)
		return
	}
	type content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type message struct {
		Role    string  `json:"role"`
		Content content `json:"content"`
	}
	msgs := make([]message, 0, len(res.Messages))
	for _, m := range res.Messages {
		role := m.Role
		if role == "" {
			role = "user"
		}
		msgs = append(msgs, message{Role: role, Content: content{Type: "text", Text: m.Text}})
	}
	out := map[string]any{"messages": msgs}
	if res.Description != "" {
		out["description"] = res.Description
	}
	s.reply(c, out)
}

func (s *Server) run(ctx context.Context, t *Tool, args json.RawMessage) (out any, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic in tool %s: %v", t.Name, p)
		}
	}()
	return t.Handler(ctx, args)
}

func (s *Server) reply(c *call, result map[string]any) {
	if c.modern {
		result["resultType"] = "complete"
		meta, _ := result["_meta"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
		}
		meta[MetaServerInfo] = s.o.Info
		result["_meta"] = meta
	}
	writeJSON(c.w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: c.req.ID, Result: result})
}

func (s *Server) fail(c *call, status, code int, msg string, data any) {
	c.errCode, c.errMsg = code, msg
	writeJSON(c.w, status, errResponse(c.req.ID, code, msg, data))
}

func errResponse(id json.RawMessage, code int, msg string, data any) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: idOrNull(id), Error: &rpcError{Code: code, Message: msg, Data: data}}
}

func idOrNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// observe reports an answered request to Options.Observer.
func (s *Server) observe(c *call, cw *countingWriter, start time.Time, requestBytes int) {
	if c.req.Method == "tools/call" && c.tool == "" {
		var p callParams
		_ = json.Unmarshal(c.req.Params, &p)
		c.tool = p.Name
	}
	var resource string
	if c.req.Method == "resources/read" {
		var p struct {
			URI string `json:"uri"`
		}
		_ = json.Unmarshal(c.req.Params, &p)
		resource = p.URI
	}
	o := Observation{
		Start:           start,
		Duration:        time.Since(start),
		Method:          c.req.Method,
		Tool:            c.tool,
		Resource:        resource,
		RequestID:       string(c.req.ID),
		ProtocolVersion: c.version,
		Client:          c.client,
		Traceparent:     c.traceparent,
		ErrorCode:       c.errCode,
		ErrorMessage:    c.errMsg,
		ToolError:       c.toolErr,
		TimedOut:        c.timedOut,
		Cancelled:       c.cancelled,
		HTTPStatus:      cw.status,
		RequestBytes:    requestBytes,
		ResponseBytes:   cw.n,
	}
	s.safely("Observe", func() { s.o.Observer.Observe(c.r.Context(), o) })
}

// safely runs an Observer method; an observer never breaks the server.
func (s *Server) safely(name string, f func()) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("mcp observer panicked", "method", name, "panic", fmt.Sprint(p))
		}
	}()
	f()
}

// countingWriter records the status code and body size of a response.
type countingWriter struct {
	http.ResponseWriter
	status int
	n      int
}

func (w *countingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *countingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.n += n
	return n, err
}

func (w *countingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
