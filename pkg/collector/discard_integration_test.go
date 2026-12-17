package collector

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	"github.com/nomukaiki/sancho-observer/pkg/testdb"
)

type identityVerifier struct{ id Identity }

func (f identityVerifier) Verify(context.Context, string) (Identity, error) { return f.id, nil }

// TestDiscard: a distribution's Verifier sets Identity.Discard (for example at a storage
// limit): the batch succeeds, nothing is stored, and the ignored events are counted per day.
func TestDiscard(t *testing.T) {
	ch := testdb.ClickHouse(t)
	ctx := context.Background()
	server := uuid.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	export := func(discard bool, n int) *collectorv1.ExportResponse {
		t.Helper()
		svc := NewService(identityVerifier{Identity{ServerID: server.String(), OrgID: uuid.NewString(), EventRetentionDays: 14, RollupRetentionDays: 30, Discard: discard}}, ch, log)
		req := &collectorv1.ExportRequest{}
		for i := 0; i < n; i++ {
			req.Events = append(req.Events, &collectorv1.McpEvent{EventId: uuid.NewString(), StartTimeUnixNano: uint64(time.Now().UnixNano()), Method: "tools/call", Target: "search"})
		}
		r := connect.NewRequest(req)
		r.Header().Set("Authorization", "Bearer x")
		res, err := svc.Export(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	if res := export(false, 3); res.GetAcceptedEvents() != 3 {
		t.Fatalf("stored batch: %v", res)
	}
	if res := export(true, 5); res.GetAcceptedEvents() != 5 || len(res.GetRejectedEvents()) != 0 {
		t.Fatalf("discarded batch must look accepted to the SDK: %v", res)
	}
	var stored, counted, ignored uint64
	if err := ch.QueryRow(ctx, `SELECT count() FROM events WHERE server_id = ?`, server).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if err := ch.QueryRow(ctx, `SELECT toUInt64(sum(events)), toUInt64(sum(ignored_events)) FROM usage_daily WHERE server_id = ?`, server).Scan(&counted, &ignored); err != nil {
		t.Fatal(err)
	}
	if stored != 3 || counted != 3 || ignored != 5 {
		t.Fatalf("stored %d, counted %d, ignored %d; want 3, 3, 5", stored, counted, ignored)
	}
}
