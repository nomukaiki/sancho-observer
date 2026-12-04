package sancho

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// Status is the outcome of one MCP request (the sancho.mcp.v1.CallStatus enum).
type Status string

// Call statuses.
const (
	StatusOK            Status = "CALL_STATUS_OK"
	StatusToolError     Status = "CALL_STATUS_TOOL_ERROR"
	StatusProtocolError Status = "CALL_STATUS_PROTOCOL_ERROR"
	StatusInputRequired Status = "CALL_STATUS_INPUT_REQUIRED"
	StatusCancelled     Status = "CALL_STATUS_CANCELLED"
	StatusTimeout       Status = "CALL_STATUS_TIMEOUT"
)

// Transport is the MCP transport a request arrived on (the sancho.mcp.v1.Transport enum).
type Transport string

// Transports.
const (
	TransportStdio          Transport = "TRANSPORT_STDIO"
	TransportStreamableHTTP Transport = "TRANSPORT_STREAMABLE_HTTP"
	TransportSSE            Transport = "TRANSPORT_SSE"
	TransportOther          Transport = "TRANSPORT_OTHER"
)

// ClientInfo identifies the MCP client (the agent or host application).
type ClientInfo struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
	Title   string `json:"title,omitempty"`
}

// Payload holds the captured arguments and result of a request. It is only sent when
// payload capture is enabled. [Client.Record] redacts and truncates it.
type Payload struct {
	ArgumentsJSON string
	ResultJSON    string
	Truncated     bool
}

// Event is one completed MCP request (request and response collapsed). Zero fields are
// filled in by [Client.Record]: EventID, StartTime (now), Status (OK), TraceID and SpanID.
type Event struct {
	EventID   string
	StartTime time.Time
	Duration  time.Duration

	// Method is the JSON-RPC method, e.g. "tools/call".
	Method string
	// Target is the tool name, prompt name or resource URI (template). Empty otherwise.
	Target string

	Status Status
	// ErrorCode is the JSON-RPC error code when Status is StatusProtocolError.
	ErrorCode    *int32
	ErrorMessage string

	Client          ClientInfo
	ProtocolVersion string
	Transport       Transport

	TraceID      string
	SpanID       string
	ParentSpanID string

	SessionKey string
	RequestID  string

	RequestBytes  int
	ResponseBytes int

	// Attributes are low-cardinality labels set by the server author.
	Attributes map[string]string
	Payload    *Payload

	// UserAgent is the HTTP User-Agent of the request (HTTP transports only). The collector
	// uses it to identify the client when Client is empty.
	UserAgent string

	// UserID, AccountID and Traits are the end user and account behind the request (see
	// [Identity]). [Client.Record] hashes the ids unless Options.HashIdentities is false, so
	// pass them as you know them.
	UserID    string
	AccountID string
	Traits    map[string]string

	// ClientCapabilities are the client's capability keys (see [CapabilityKeys]), e.g.
	// "elicitation", "sampling", "extensions.io.modelcontextprotocol/ui". A non-nil (even
	// empty) slice means the capabilities were known for this request; nil means unknown.
	ClientCapabilities []string
}

// wireEvent is the Connect JSON form of sancho.collector.v1.McpEvent: 64-bit integers are
// strings, enums are names.
type wireEvent struct {
	EventID           string            `json:"eventId"`
	StartTimeUnixNano string            `json:"startTimeUnixNano"`
	DurationUs        string            `json:"durationUs"`
	Method            string            `json:"method"`
	Target            string            `json:"target,omitempty"`
	Status            Status            `json:"status"`
	ErrorCode         *int32            `json:"errorCode,omitempty"`
	ErrorMessage      string            `json:"errorMessage,omitempty"`
	Client            *ClientInfo       `json:"client,omitempty"`
	ProtocolVersion   string            `json:"protocolVersion,omitempty"`
	Transport         Transport         `json:"transport,omitempty"`
	TraceID           string            `json:"traceId,omitempty"`
	SpanID            string            `json:"spanId,omitempty"`
	ParentSpanID      string            `json:"parentSpanId,omitempty"`
	SessionKey        string            `json:"sessionKey,omitempty"`
	JSONRPCRequestID  string            `json:"jsonrpcRequestId,omitempty"`
	RequestBytes      uint32            `json:"requestBytes,omitempty"`
	ResponseBytes     uint32            `json:"responseBytes,omitempty"`
	Attributes        map[string]string `json:"attributes,omitempty"`
	Payload           *wirePayload      `json:"payload,omitempty"`
	UserAgent         string            `json:"userAgent,omitempty"`
	UserID            string            `json:"userId,omitempty"`
	AccountID         string            `json:"accountId,omitempty"`
	Traits            map[string]string `json:"traits,omitempty"`
	// ADR 0015
	ClientCapabilities      []string `json:"clientCapabilities,omitempty"`
	ClientCapabilitiesKnown bool     `json:"clientCapabilitiesKnown,omitempty"`
}

type wirePayload struct {
	ArgumentsJSON string `json:"argumentsJson,omitempty"`
	ResultJSON    string `json:"resultJson,omitempty"`
	Truncated     bool   `json:"truncated,omitempty"`
}

type wireResource struct {
	SDKName       string            `json:"sdkName"`
	SDKVersion    string            `json:"sdkVersion"`
	SDKLanguage   string            `json:"sdkLanguage"`
	ServerName    string            `json:"serverName,omitempty"`
	ServerVersion string            `json:"serverVersion,omitempty"`
	InstanceID    string            `json:"instanceId"`
	Attributes    map[string]string `json:"attributes,omitempty"`
}

// exportRequest is an ExportRequest, or an ExportFeedbackRequest when Feedback is set (a
// batch holds either events and catalogs or feedback).
type exportRequest struct {
	Resource wireResource   `json:"resource"`
	Events   []wireEvent    `json:"events,omitempty"`
	Catalogs []wireCatalog  `json:"catalogs,omitempty"`
	Feedback []wireFeedback `json:"feedback,omitempty"`
}

func (r *exportRequest) isFeedback() bool { return len(r.Feedback) > 0 }

func (r *exportRequest) describe() string {
	if r.isFeedback() {
		return strconv.Itoa(len(r.Feedback)) + " feedback items"
	}
	return strconv.Itoa(len(r.Events)) + " events"
}

type rejected struct {
	EventID string `json:"eventId"`
	Reason  string `json:"reason"`
}

// exportResponse is an ExportResponse or an ExportFeedbackResponse.
type exportResponse struct {
	AcceptedEvents   uint32     `json:"acceptedEvents"`
	RejectedEvents   []rejected `json:"rejectedEvents"`
	AcceptedFeedback uint32     `json:"acceptedFeedback"`
	RejectedFeedback []rejected `json:"rejectedFeedback"`
	BackoffMs        uint32     `json:"backoffMs"`
}

const (
	maxErrorMessage = 1024
	maxUserAgent    = 256
)

// toWire fills defaults and converts e to its wire form.
func (e *Event) toWire(capture bool, redact func(string) bool) wireEvent {
	if e.EventID == "" {
		e.EventID = newUUID()
	}
	if e.StartTime.IsZero() {
		e.StartTime = time.Now()
	}
	if e.Status == "" {
		e.Status = StatusOK
	}
	if e.TraceID == "" {
		e.TraceID = randomHex(16)
	}
	if e.SpanID == "" {
		e.SpanID = randomHex(8)
	}
	w := wireEvent{
		EventID:           e.EventID,
		StartTimeUnixNano: strconv.FormatInt(e.StartTime.UnixNano(), 10),
		DurationUs:        strconv.FormatInt(max(e.Duration.Microseconds(), 0), 10),
		Method:            e.Method,
		Target:            e.Target,
		Status:            e.Status,
		ErrorCode:         e.ErrorCode,
		ErrorMessage:      truncateString(e.ErrorMessage, maxErrorMessage),
		ProtocolVersion:   e.ProtocolVersion,
		Transport:         e.Transport,
		TraceID:           e.TraceID,
		SpanID:            e.SpanID,
		ParentSpanID:      e.ParentSpanID,
		SessionKey:        e.SessionKey,
		JSONRPCRequestID:  e.RequestID,
		RequestBytes:      clampUint32(e.RequestBytes),
		ResponseBytes:     clampUint32(e.ResponseBytes),
		Attributes:        e.Attributes,
		UserAgent:         truncateString(strings.TrimSpace(e.UserAgent), maxUserAgent),
	}
	if e.ClientCapabilities != nil {
		w.ClientCapabilitiesKnown = true
		if len(e.ClientCapabilities) > 0 {
			w.ClientCapabilities = e.ClientCapabilities
		}
	}
	if e.Client != (ClientInfo{}) {
		c := e.Client
		w.Client = &c
	}
	if capture && e.Payload != nil {
		args, t1 := redactAndTruncate(e.Payload.ArgumentsJSON, redact)
		res, t2 := redactAndTruncate(e.Payload.ResultJSON, redact)
		w.Payload = &wirePayload{ArgumentsJSON: args, ResultJSON: res, Truncated: e.Payload.Truncated || t1 || t2}
	}
	return w
}

func clampUint32(n int) uint32 {
	if n < 0 {
		return 0
	}
	if uint64(n) > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(n)
}
