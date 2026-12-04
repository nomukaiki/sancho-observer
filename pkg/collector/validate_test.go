package collector

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
)

func validEvent(now time.Time) *collectorv1.McpEvent {
	return &collectorv1.McpEvent{
		EventId:           uuid.NewString(),
		StartTimeUnixNano: uint64(now.Add(-time.Second).UnixNano()),
		DurationUs:        1500,
		Method:            "tools/call",
		Target:            "search",
		Status:            mcpv1.CallStatus_CALL_STATUS_TOOL_ERROR,
		Client:            &mcpv1.ClientInfo{Name: "claude-code", Version: "2.0"},
		Transport:         mcpv1.Transport_TRANSPORT_STDIO,
		TraceId:           "4BF92F3577B34DA6A3CE929D0E0E4736",
		SpanId:            "not-hex!",
	}
}

func TestToRowValid(t *testing.T) {
	now := time.Now()
	r, err := ToRow(validEvent(now), now)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "tool_error" || r.Transport != "stdio" || r.ClientName != "claude-code" {
		t.Fatalf("unexpected mapping: %+v", r)
	}
	if r.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace id not normalized: %q", r.TraceID)
	}
	if r.SpanID != "" {
		t.Fatalf("invalid span id should be dropped, got %q", r.SpanID)
	}
}

func TestToRowRejects(t *testing.T) {
	now := time.Now()
	cases := map[string]func(e *collectorv1.McpEvent){
		"bad id":    func(e *collectorv1.McpEvent) { e.EventId = "x" },
		"no time":   func(e *collectorv1.McpEvent) { e.StartTimeUnixNano = 0 },
		"too old":   func(e *collectorv1.McpEvent) { e.StartTimeUnixNano = uint64(now.Add(-8 * 24 * time.Hour).UnixNano()) },
		"future":    func(e *collectorv1.McpEvent) { e.StartTimeUnixNano = uint64(now.Add(2 * time.Hour).UnixNano()) },
		"no method": func(e *collectorv1.McpEvent) { e.Method = "  " },
	}
	for name, mut := range cases {
		e := validEvent(now)
		mut(e)
		if _, err := ToRow(e, now); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
	}
}

func TestTruncation(t *testing.T) {
	now := time.Now()
	e := validEvent(now)
	e.Target = strings.Repeat("é", 1000) // multi-byte: must stay valid UTF-8
	e.Payload = &collectorv1.Payload{ArgumentsJson: `{"a":"` + strings.Repeat("x", 70*1024) + `"}`, ResultJson: "not json"}
	attrs := map[string]string{}
	for i := 0; i < 100; i++ {
		attrs[strings.Repeat("k", i+1)] = "v"
	}
	e.Attributes = attrs
	r, err := ToRow(e, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Target) > maxTargetLen || !strings.HasPrefix(r.Target, "é") || strings.ContainsRune(r.Target, '�') {
		t.Fatalf("bad target truncation: len %d", len(r.Target))
	}
	if !r.PayloadTruncated || len(r.ArgumentsJSON) > maxPayloadLen {
		t.Fatal("payload should be truncated")
	}
	if r.ResultJSON != `"not json"` {
		t.Fatalf("invalid JSON should be stored as a JSON string, got %q", r.ResultJSON)
	}
	if len(r.Attributes) != maxAttributes {
		t.Fatalf("attributes not bounded: %d", len(r.Attributes))
	}
}

func TestToRowIdentity(t *testing.T) {
	now := time.Now()
	e := validEvent(now)
	e.UserId = "  fcdec6df4d44dbc637c7c5b58efface5\n"
	e.AccountId = strings.Repeat("a", 200) + "\x00"
	e.Traits = map[string]string{" plan ": " pro ", "": "dropped"}
	for i := range 20 {
		e.Traits["k"+strings.Repeat("x", i)] = strings.Repeat("v", 300)
	}
	r, err := ToRow(e, now)
	if err != nil {
		t.Fatal(err)
	}
	if r.UserID != "fcdec6df4d44dbc637c7c5b58efface5" {
		t.Fatalf("user id not normalized: %q", r.UserID)
	}
	if len(r.AccountID) != maxIdentityLen || strings.ContainsRune(r.AccountID, 0) {
		t.Fatalf("account id not bounded: %d bytes", len(r.AccountID))
	}
	if len(r.Traits) != maxTraits || r.Traits["plan"] != "pro" {
		t.Fatalf("traits not bounded/normalized: %v", r.Traits)
	}
	if _, ok := r.Traits[""]; ok {
		t.Fatal("empty trait key kept")
	}
	for k, v := range r.Traits {
		if len(k) > maxTraitKeyLen || len(v) > maxTraitValLen {
			t.Fatalf("trait %q too long", k)
		}
	}
	// Same input, same kept subset (deterministic, not map-order dependent).
	r2, _ := ToRow(e, now)
	for k := range r.Traits {
		if _, ok := r2.Traits[k]; !ok {
			t.Fatalf("trait subset differs between runs: %v vs %v", r.Traits, r2.Traits)
		}
	}

	empty, err := ToRow(validEvent(now), now)
	if err != nil || empty.UserID != "" || empty.AccountID != "" || empty.Traits == nil || len(empty.Traits) != 0 {
		t.Fatalf("event without identity: %+v %v", empty, err)
	}
}
