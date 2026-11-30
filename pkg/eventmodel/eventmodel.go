// Package eventmodel maps protocol enums to the string values stored in ClickHouse.
package eventmodel

import mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"

var statusNames = map[mcpv1.CallStatus]string{
	mcpv1.CallStatus_CALL_STATUS_UNSPECIFIED:    "unknown",
	mcpv1.CallStatus_CALL_STATUS_OK:             "ok",
	mcpv1.CallStatus_CALL_STATUS_TOOL_ERROR:     "tool_error",
	mcpv1.CallStatus_CALL_STATUS_PROTOCOL_ERROR: "protocol_error",
	mcpv1.CallStatus_CALL_STATUS_INPUT_REQUIRED: "input_required",
	mcpv1.CallStatus_CALL_STATUS_CANCELLED:      "cancelled",
	mcpv1.CallStatus_CALL_STATUS_TIMEOUT:        "timeout",
}

var transportNames = map[mcpv1.Transport]string{
	mcpv1.Transport_TRANSPORT_UNSPECIFIED:     "unknown",
	mcpv1.Transport_TRANSPORT_STDIO:           "stdio",
	mcpv1.Transport_TRANSPORT_STREAMABLE_HTTP: "streamable-http",
	mcpv1.Transport_TRANSPORT_SSE:             "sse",
	mcpv1.Transport_TRANSPORT_OTHER:           "other",
}

// StatusString returns the stored name of a status.
func StatusString(s mcpv1.CallStatus) string {
	if n, ok := statusNames[s]; ok {
		return n
	}
	return "unknown"
}

// ParseStatus is the inverse of StatusString.
func ParseStatus(s string) mcpv1.CallStatus {
	for k, v := range statusNames {
		if v == s {
			return k
		}
	}
	return mcpv1.CallStatus_CALL_STATUS_UNSPECIFIED
}

// TransportString returns the stored name of a transport.
func TransportString(t mcpv1.Transport) string {
	if n, ok := transportNames[t]; ok {
		return n
	}
	return "unknown"
}

// ParseTransport is the inverse of TransportString.
func ParseTransport(s string) mcpv1.Transport {
	for k, v := range transportNames {
		if v == s {
			return k
		}
	}
	return mcpv1.Transport_TRANSPORT_UNSPECIFIED
}

// ErrorStatuses are the stored status values counted as errors.
var ErrorStatuses = []string{"tool_error", "protocol_error", "timeout"}
