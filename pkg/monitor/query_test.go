package monitor

import (
	"testing"
	"time"

	"github.com/google/uuid"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

func TestAutoStep(t *testing.T) {
	now := time.Now()
	cases := []struct {
		span time.Duration
		want uint32
	}{
		{time.Hour, 60},
		{24 * time.Hour, 600},
		{7 * 24 * time.Hour, 3 * 3600},
		{30 * 24 * time.Hour, 6 * 3600},
	}
	for _, c := range cases {
		if got := autoStep(window{start: now.Add(-c.span), end: now}, 0); got != c.want {
			t.Errorf("span %v: got %d want %d", c.span, got, c.want)
		}
	}
	if got := autoStep(window{start: now.Add(-time.Hour), end: now}, 300); got != 300 {
		t.Errorf("explicit step ignored: %d", got)
	}
}

func TestPageTokenRoundTrip(t *testing.T) {
	ts := time.UnixMicro(1795944255105404)
	id := uuid.NewString()
	gotTS, gotID, err := decodePageToken(encodePageToken(ts, id))
	if err != nil || gotTS != ts.UnixMicro() || gotID != id {
		t.Fatalf("round trip failed: %v %v %v", gotTS, gotID, err)
	}
	for _, bad := range []string{"", "!!", "bm9waXBl"} {
		if _, _, err := decodePageToken(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestNewWhere(t *testing.T) {
	now := time.Now()
	w := window{start: now.Add(-time.Hour), end: now}
	if _, err := newWhere("not-a-uuid", "minute", w, nil); err == nil {
		t.Fatal("expected invalid server id")
	}
	q, err := newWhere(uuid.NewString(), "minute", w, []*monitorv1.Filter{
		{Dimension: monitorv1.Dimension_DIMENSION_TARGET, Values: []string{"a", "b"}},
		{Dimension: monitorv1.Dimension_DIMENSION_CLIENT_NAME}, // empty values are ignored
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(q.sql) != 4 || len(q.args) != 4 {
		t.Fatalf("unexpected clause count: %v", q.sql)
	}
	if _, err := newWhere(uuid.NewString(), "minute", w, []*monitorv1.Filter{{Dimension: 99}}); err == nil {
		t.Fatal("unknown dimension must be rejected")
	}
}

func TestResolveRange(t *testing.T) {
	now := time.Now()
	w, err := resolveRange(nil, now)
	if err != nil || w.end != now || now.Sub(w.start) != defaultRange {
		t.Fatalf("default range wrong: %+v %v", w, err)
	}
}

func TestServiceAccountEmail(t *testing.T) {
	if _, err := ServiceAccountEmail(`{"type":"authorized_user"}`); err == nil {
		t.Fatal("expected rejection")
	}
	got, err := ServiceAccountEmail(`{"type":"service_account","client_email":"a@b.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nx\n-----END PRIVATE KEY-----\n"}`)
	if err != nil || got != "a@b.iam.gserviceaccount.com" {
		t.Fatalf("got %q %v", got, err)
	}
	if !validIdent("mcp_events") || validIdent("bad-name") || validIdent("1abc") {
		t.Fatal("identifier validation wrong")
	}
}
