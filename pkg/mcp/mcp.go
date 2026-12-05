// Package mcp is a small, dependency-free, stateless MCP server over Streamable HTTP that
// serves tools. It answers with application/json only (no SSE) and keeps no sessions.
//
// Protocol revisions:
//   - 2026-07-28: no initialize; every request carries
//     _meta["io.modelcontextprotocol/protocolVersion"] and the MCP-Protocol-Version,
//     Mcp-Method and (for tools/call) Mcp-Name headers, which must match the body.
//     server/discover describes the server.
//   - 2025-11-25, 2025-06-18, 2025-03-26: initialize / notifications/initialized, then
//     requests with an optional MCP-Protocol-Version header. Served statelessly: no
//     Mcp-Session-Id is issued.
//
// Authentication is done in front of the handler (see package oauth); per-tool scopes are
// checked with Options.Scopes.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Protocol revisions.
const (
	Version20260728 = "2026-07-28"
	Version20251125 = "2025-11-25"
	Version20250618 = "2025-06-18"
	Version20250326 = "2025-03-26"
)

// LegacyVersions are the initialize-era revisions served, newest first.
var LegacyVersions = []string{Version20251125, Version20250618, Version20250326}

// SupportedVersions lists every revision served, newest first.
var SupportedVersions = append([]string{Version20260728}, LegacyVersions...)

// _meta keys (2026-07-28).
const (
	MetaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	MetaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
	MetaClientInfo         = "io.modelcontextprotocol/clientInfo"
	MetaServerInfo         = "io.modelcontextprotocol/serverInfo"
)

// MCP Apps (interactive UI resources rendered by the host, extension
// io.modelcontextprotocol/ui).
const (
	// UIExtension is the extension identifier advertised in capabilities.extensions.
	UIExtension = "io.modelcontextprotocol/ui"
	// UIMimeType is the MIME type of an MCP App HTML resource.
	UIMimeType = "text/html;profile=mcp-app"
)

// JSON-RPC and MCP error codes.
const (
	CodeParseError         = -32700
	CodeInvalidRequest     = -32600
	CodeMethodNotFound     = -32601
	CodeInvalidParams      = -32602
	CodeInternalError      = -32603
	CodeHeaderMismatch     = -32020
	CodeUnsupportedVersion = -32022
)

// Implementation identifies the server (serverInfo).
type Implementation struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
	// Icons are shown by clients next to the server's name (2025-11-25 and later; older
	// clients ignore the field).
	Icons []Icon `json:"icons,omitempty"`
}

// Icon is an image a client may show for the server. Src should be an absolute https URL:
// clients fetch it from their own servers, and some do not render data: URIs or SVG, so list
// a PNG first.
type Icon struct {
	Src      string `json:"src"`
	MimeType string `json:"mimeType,omitempty"`
	// Sizes are "WxH" values (for example "256x256"), or "any" for scalable formats.
	Sizes []string `json:"sizes,omitempty"`
	// Theme is "light" or "dark" when the icon is meant for that background only.
	Theme string `json:"theme,omitempty"`
}

// ClientInfo identifies the calling client, when it says.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// Annotations are behaviour hints for clients (untrusted by them).
type Annotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// Bool returns a pointer to b, for Annotations.
func Bool(b bool) *bool { return &b }

// Handler runs a tool. args is the raw "arguments" object ({} when absent). The returned
// value is sent as structuredContent and as a JSON text block. Return a *ToolError for
// errors the model should see and may correct; other errors are logged and reported
// generically.
type Handler func(ctx context.Context, args json.RawMessage) (any, error)

// Tool is a tool definition plus its handler.
type Tool struct {
	Name         string
	Title        string
	Description  string
	InputSchema  map[string]any
	OutputSchema map[string]any
	Annotations  *Annotations
	// Meta is sent as the tool's _meta, for example {"ui": {"resourceUri": "ui://…"}} to
	// have MCP Apps hosts render a UI resource with the tool's results.
	Meta map[string]any
	// Scope the caller must hold (see Options.Scopes). Empty means any authenticated caller.
	Scope   string
	Handler Handler
}

// Result is a tool result with separate audiences: Text is what the model reads (a concise
// summary), Structured is sent as structuredContent (for UIs and programmatic clients) and
// Meta as the result's _meta. A handler may return a *Result instead of a plain value; a
// plain value is sent as structuredContent and as its JSON text. Empty Text means the JSON of
// Structured.
type Result struct {
	Text       string
	Structured any
	Meta       map[string]any
}

// Resource is a static resource served by resources/list and resources/read (for example an
// MCP App's HTML, MimeType UIMimeType).
type Resource struct {
	URI         string
	Name        string
	Title       string
	Description string
	MimeType    string
	// Meta is sent as _meta on the listing and on the contents, for example
	// {"ui": {"prefersBorder": true, "csp": {...}}}.
	Meta map[string]any
	Text string
}

// Prompt is a prompt template served by prompts/list and prompts/get.
type Prompt struct {
	Name        string
	Title       string
	Description string
	Arguments   []PromptArgument
	// Scope the caller must hold (see Options.Scopes). Empty means any authenticated caller.
	Scope   string
	Handler PromptHandler
}

// PromptArgument describes one argument of a prompt.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptHandler renders a prompt. Return a *ToolError for errors the caller can act on (sent
// as invalid params).
type PromptHandler func(ctx context.Context, args map[string]string) (*PromptResult, error)

// PromptResult is the result of prompts/get: text messages.
type PromptResult struct {
	Description string
	Messages    []PromptMessage
}

// PromptMessage is one text message of a prompt ("user" or "assistant").
type PromptMessage struct {
	Role string
	Text string
}

// ToolError is a tool execution error reported to the model with isError: true.
type ToolError struct{ Message string }

func (e *ToolError) Error() string { return e.Message }

// Errorf returns a *ToolError.
func Errorf(format string, args ...any) error {
	return &ToolError{Message: fmt.Sprintf(format, args...)}
}

// AsToolError reports whether err is (or wraps) a *ToolError.
func AsToolError(err error) (*ToolError, bool) {
	var te *ToolError
	ok := errors.As(err, &te)
	return te, ok
}

type requestInfoKey struct{}

// RequestInfo describes the MCP request being served; available to tool handlers through
// RequestInfoFrom.
type RequestInfo struct {
	ProtocolVersion string
	Client          ClientInfo
	Method          string
	Tool            string
}

// RequestInfoFrom returns the MCP request info of a tool call context.
func RequestInfoFrom(ctx context.Context) (RequestInfo, bool) {
	ri, ok := ctx.Value(requestInfoKey{}).(RequestInfo)
	return ri, ok
}

// Observer is told about the server and every request it answers, for example to report
// the server's own usage to a Sancho collector. Calls are synchronous and must be fast; a
// panic is recovered and logged. Implementations must not keep args or results beyond what
// they report.
type Observer interface {
	// Started is called once by NewServer with the server info and its tools, sorted by
	// name (the tools/list result).
	Started(info Implementation, tools []ToolInfo)
	// Observe is called after a JSON-RPC request has been answered. Notifications and
	// bodies that are not a JSON-RPC request are not observed. ctx is the request context.
	Observe(ctx context.Context, o Observation)
}

// Observation describes one answered request.
type Observation struct {
	Start    time.Time
	Duration time.Duration
	// Method is the JSON-RPC method; Tool is params.name for tools/call, Resource is
	// params.uri for resources/read.
	Method   string
	Tool     string
	Resource string
	// RequestID is the raw JSON-RPC id.
	RequestID       string
	ProtocolVersion string
	Client          ClientInfo
	// Traceparent is _meta.traceparent (W3C trace context), when the client sent one.
	Traceparent string

	// ErrorCode is the JSON-RPC error code when the request got an error response, else 0.
	ErrorCode int
	// ErrorMessage is the JSON-RPC error message, or the text of a tool error.
	ErrorMessage string
	// ToolError is set when tools/call returned a result with isError: true.
	ToolError bool
	// TimedOut is set when a tool ran into Options.ToolTimeout; Cancelled when the client
	// went away first.
	TimedOut  bool
	Cancelled bool

	// HTTPStatus is the status code of the response.
	HTTPStatus    int
	RequestBytes  int
	ResponseBytes int
}

// Wire types.

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (r *rpcRequest) isNotification() bool { return len(r.ID) == 0 || string(r.ID) == "null" }

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type requestMeta struct {
	ProtocolVersion string      `json:"io.modelcontextprotocol/protocolVersion"`
	ClientInfo      *ClientInfo `json:"io.modelcontextprotocol/clientInfo"`
	Traceparent     string      `json:"traceparent"`
}

type baseParams struct {
	Meta *requestMeta `json:"_meta"`
}

type initializeParams struct {
	ProtocolVersion string     `json:"protocolVersion"`
	ClientInfo      ClientInfo `json:"clientInfo"`
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// ToolInfo is a tool as listed by tools/list.
type ToolInfo struct {
	Name         string         `json:"name"`
	Title        string         `json:"title,omitempty"`
	Description  string         `json:"description,omitempty"`
	InputSchema  map[string]any `json:"inputSchema"`
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
	Annotations  *Annotations   `json:"annotations,omitempty"`
	Meta         map[string]any `json:"_meta,omitempty"`
}

type resourceJSON struct {
	URI         string         `json:"uri"`
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description,omitempty"`
	MimeType    string         `json:"mimeType,omitempty"`
	Size        int            `json:"size,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

type resourceContents struct {
	URI      string         `json:"uri"`
	MimeType string         `json:"mimeType,omitempty"`
	Text     string         `json:"text"`
	Meta     map[string]any `json:"_meta,omitempty"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}
