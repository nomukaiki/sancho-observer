package collector

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	"github.com/nomukaiki/sancho-observer/pkg/eventmodel"
)

// Limits applied to incoming data.
const (
	MaxEventsPerBatch   = 1000
	MaxCatalogsPerBatch = 5
	maxMethodLen        = 128
	maxTargetLen        = 512
	maxErrorLen         = 1024
	maxShortLen         = 256
	maxAttributes       = 32
	maxAttrKeyLen       = 64
	maxAttrValLen       = 256
	maxPayloadLen       = 64 * 1024
	maxPast             = 7 * 24 * time.Hour
	maxFuture           = time.Hour
)

// Row is one event ready for insertion into ClickHouse (column order matches insertColumns).
type Row struct {
	EventID          uuid.UUID
	Timestamp        time.Time
	DurationUS       uint64
	Method           string
	Target           string
	Status           string
	ErrorCode        *int32
	ErrorMessage     string
	ClientName       string
	ClientVersion    string
	ClientTitle      string
	ProtocolVersion  string
	Transport        string
	TraceID          string
	SpanID           string
	ParentSpanID     string
	SessionKey       string
	JSONRPCRequestID string
	RequestBytes     uint32
	ResponseBytes    uint32
	ArgumentsJSON    string
	ResultJSON       string
	PayloadTruncated bool
	Attributes       map[string]string
	UserAgent        string
	// ClientInferred is set when the collector filled in the client from the User-Agent.
	ClientInferred bool
	// ClientCapabilities are normalized capability keys (ADR 0015); ClientCapabilitiesKnown
	// is false when the SDK could not see the client's capabilities.
	ClientCapabilities      []string
	ClientCapabilitiesKnown bool
}

// ToRow validates and normalizes one event. It returns an error for events that must be
// rejected; oversize fields are truncated rather than rejected.
func ToRow(e *collectorv1.McpEvent, now time.Time) (Row, error) {
	id, err := uuid.Parse(e.GetEventId())
	if err != nil {
		return Row{}, fmt.Errorf("event_id must be a UUID")
	}
	if e.GetStartTimeUnixNano() == 0 {
		return Row{}, fmt.Errorf("start_time_unix_nano is required")
	}
	ts := time.Unix(0, int64(e.GetStartTimeUnixNano())).UTC()
	if ts.Before(now.Add(-maxPast)) || ts.After(now.Add(maxFuture)) {
		return Row{}, fmt.Errorf("start_time out of accepted range")
	}
	method := strings.TrimSpace(e.GetMethod())
	if method == "" {
		return Row{}, fmt.Errorf("method is required")
	}
	r := Row{
		EventID:          id,
		Timestamp:        ts,
		DurationUS:       e.GetDurationUs(),
		Method:           trunc(method, maxMethodLen),
		Target:           trunc(e.GetTarget(), maxTargetLen),
		Status:           eventmodel.StatusString(e.GetStatus()),
		ErrorMessage:     trunc(e.GetErrorMessage(), maxErrorLen),
		ClientName:       trunc(e.GetClient().GetName(), maxShortLen),
		ClientVersion:    trunc(e.GetClient().GetVersion(), maxShortLen),
		ClientTitle:      trunc(e.GetClient().GetTitle(), maxShortLen),
		ProtocolVersion:  trunc(e.GetProtocolVersion(), 32),
		Transport:        eventmodel.TransportString(e.GetTransport()),
		TraceID:          hexOrEmpty(e.GetTraceId(), 32),
		SpanID:           hexOrEmpty(e.GetSpanId(), 16),
		ParentSpanID:     hexOrEmpty(e.GetParentSpanId(), 16),
		SessionKey:       trunc(e.GetSessionKey(), maxShortLen),
		JSONRPCRequestID: trunc(e.GetJsonrpcRequestId(), maxShortLen),
		RequestBytes:     e.GetRequestBytes(),
		ResponseBytes:    e.GetResponseBytes(),
		Attributes:       Attributes(e.GetAttributes()),
		UserAgent:        trunc(strings.TrimSpace(e.GetUserAgent()), maxShortLen),
	}
	r.ClientCapabilities, r.ClientCapabilitiesKnown = Capabilities(e.GetClientCapabilities(), e.GetClientCapabilitiesKnown())
	if e.ErrorCode != nil {
		c := e.GetErrorCode()
		r.ErrorCode = &c
	}
	if p := e.GetPayload(); p != nil {
		r.ArgumentsJSON, r.PayloadTruncated = truncJSON(p.GetArgumentsJson())
		var t bool
		r.ResultJSON, t = truncJSON(p.GetResultJson())
		r.PayloadTruncated = r.PayloadTruncated || t || p.GetTruncated()
	}
	return r, nil
}

// Attributes bounds the number and size of free-form labels.
func Attributes(in map[string]string) map[string]string {
	out := make(map[string]string, min(len(in), maxAttributes))
	for k, v := range in {
		if len(out) >= maxAttributes {
			break
		}
		if k == "" {
			continue
		}
		out[trunc(k, maxAttrKeyLen)] = trunc(v, maxAttrValLen)
	}
	return out
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s
}

func truncJSON(s string) (string, bool) {
	if len(s) <= maxPayloadLen {
		if s != "" && !json.Valid([]byte(s)) {
			b, _ := json.Marshal(s) // store invalid JSON as a JSON string
			return trunc(string(b), maxPayloadLen), false
		}
		return s, false
	}
	return trunc(s, maxPayloadLen), true
}

func hexOrEmpty(s string, n int) string {
	s = strings.ToLower(s)
	if len(s) != n {
		return ""
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return s
}
