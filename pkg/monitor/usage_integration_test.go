package monitor

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// insertSized inserts n tool calls of server at t with a captured argument payload and the
// given retention, as the collector would.
func (e *env) insertSized(serverID string, at time.Time, n int, args string, retention uint16) {
	e.t.Helper()
	batch, err := e.ch.PrepareBatch(context.Background(), `INSERT INTO events (server_id, event_id, timestamp, method, target, status, client_name, arguments_json, retention_days)`)
	if err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if err := batch.Append(uuid.MustParse(serverID), uuid.New(), at, "tools/call", "search", "ok", "claude-code", args, retention); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := batch.Send(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) usage(u *user) *monitorv1.GetUsageResponse {
	e.t.Helper()
	res, err := u.usage.GetUsage(context.Background(), connect.NewRequest(&monitorv1.GetUsageRequest{Days: 30}))
	if err != nil {
		e.t.Fatal(err)
	}
	return res.Msg
}

// TestUsage: storage is the logical size of the raw events a team keeps, broken down by
// server, method and age; it drops when retention ages events out; teams see only their own.
func TestUsage(t *testing.T) {
	var quotaFor uuid.UUID
	e := newEnvWith(t, func(o *Options) {
		o.StorageQuota = func(_ context.Context, org uuid.UUID) (*account.StorageQuota, error) {
			if org != quotaFor {
				return nil, nil
			}
			return &account.StorageQuota{LimitBytes: 500 << 20, Label: "Free", Detail: "500 MB per team", Notice: "New events are ignored"}, nil
		}
	})
	ctx := context.Background()
	ann := e.newUser("ann@example.com")
	quotaFor = ann.orgID
	zed := e.newUser("zed@example.com")
	if got := e.usage(ann); got.GetStoredBytes() != 0 || got.GetEventRetentionDays() != 30 {
		t.Fatalf("empty team: %v", got)
	}
	docs, err := ann.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "Docs", WithoutToken: true}))
	if err != nil {
		t.Fatal(err)
	}
	other, err := zed.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "Other", WithoutToken: true}))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	e.insertSized(docs.Msg.GetServer().GetId(), now, 10, `{"query":"hello world"}`, 30)
	e.insertSized(docs.Msg.GetServer().GetId(), now.AddDate(0, 0, -10), 5, "", 30)
	e.insertSized(other.Msg.GetServer().GetId(), now, 100, `{"big":"payload"}`, 30)

	u := e.usage(ann)
	if u.GetStoredEvents() != 15 || u.GetStoredBytes() == 0 || u.GetPayloadBytes() == 0 || u.GetPayloadBytes() >= u.GetStoredBytes() {
		t.Fatalf("storage: %v", u)
	}
	if len(u.GetByServer()) != 1 || u.GetByServer()[0].GetLabel() != "Docs" || u.GetByServer()[0].GetBytes() != u.GetStoredBytes() {
		t.Fatalf("by server (only the team's own): %v", u.GetByServer())
	}
	if len(u.GetByKind()) != 1 || u.GetByKind()[0].GetKey() != "tools" {
		t.Fatalf("by kind: %v", u.GetByKind())
	}
	if a := u.GetByAge()[0]; a.GetOlderThanDays() != 7 || a.GetEvents() != 5 || a.GetBytes() == 0 {
		t.Fatalf("older than 7 days: %v", a)
	}
	if n := len(u.GetGrowth()); n != 11 || u.GetGrowth()[n-1].GetStoredBytes() != u.GetStoredBytes() {
		t.Fatalf("growth: %d points %v", n, u.GetGrowth())
	}
	if len(u.GetActivity()) != 30 {
		t.Fatalf("activity days: %d", len(u.GetActivity()))
	}
	me, err := ann.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil || me.Msg.GetStorageQuota().GetLimitBytes() != 500<<20 || me.Msg.GetStorageQuota().GetNotice() == "" {
		t.Fatalf("quota on GetCurrentUser: %v %v", me.Msg.GetStorageQuota(), err)
	}
	if zme, _ := zed.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{})); zme.Msg.GetStorageQuota() != nil {
		t.Fatalf("quota for a team without one: %v", zme.Msg.GetStorageQuota())
	}
	before := u.GetStoredBytes()

	// Shorter retention: the 10-day-old events leave the total (the mutation runs in the
	// background, like the TTL delete it schedules).
	if _, err := ann.sets.UpdateStorageSettings(ctx, connect.NewRequest(&monitorv1.UpdateStorageSettingsRequest{
		Settings: &monitorv1.StorageSettings{EventRetentionDays: 7, RollupRetentionDays: 30}})); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		u = e.usage(ann)
		if u.GetStoredEvents() == 10 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage after retention 7 days: %d events, %d bytes (was %d)", u.GetStoredEvents(), u.GetStoredBytes(), before)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if u.GetStoredBytes() >= before || u.GetEventRetentionDays() != 7 {
		t.Fatalf("bytes did not drop: %d >= %d", u.GetStoredBytes(), before)
	}
	total, err := StoredBytes(ctx, e.ch, []uuid.UUID{uuid.MustParse(docs.Msg.GetServer().GetId())})
	if err != nil || total != u.GetStoredBytes() {
		t.Fatalf("StoredBytes = %d %v, want %d", total, err, u.GetStoredBytes())
	}
}
