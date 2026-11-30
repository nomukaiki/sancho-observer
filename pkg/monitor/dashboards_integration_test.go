package monitor

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/account"
)

func statWidget(serverID string) *monitorv1.Widget {
	return &monitorv1.Widget{Type: monitorv1.WidgetType_WIDGET_TYPE_STAT, ServerId: serverID}
}

// TestDashboardTenantIsolation checks that every DashboardService RPC is scoped to the
// caller's organization, including references to MCP servers inside dashboards.
func TestDashboardTenantIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice, bob := e.newUser("alice@example.com"), e.newUser("bob@example.com")

	srvA := mustServer(t, alice, "alice-mcp")
	srvB := mustServer(t, bob, "bob-mcp")

	created, err := alice.dash.CreateDashboard(ctx, connect.NewRequest(&monitorv1.CreateDashboardRequest{Dashboard: &monitorv1.Dashboard{
		Name: "Ops", ServerId: srvA, Widgets: []*monitorv1.Widget{statWidget("")},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	dA := created.Msg.GetDashboard()

	// Alice sees and changes her dashboard.
	list, err := alice.dash.ListDashboards(ctx, connect.NewRequest(&monitorv1.ListDashboardsRequest{}))
	if err != nil || len(list.Msg.GetDashboards()) != 1 || list.Msg.GetDashboards()[0].GetId() != dA.GetId() {
		t.Fatalf("alice ListDashboards: %v %v", err, list)
	}
	dA.Name = "Ops (renamed)"
	upd, err := alice.dash.UpdateDashboard(ctx, connect.NewRequest(&monitorv1.UpdateDashboardRequest{Dashboard: dA}))
	if err != nil || upd.Msg.GetDashboard().GetVersion() != 2 {
		t.Fatalf("alice UpdateDashboard: %v %v", err, upd)
	}
	dA = upd.Msg.GetDashboard()

	// Bob sees nothing of Alice's: her dashboard is "not found" for every RPC, and he cannot
	// point his own dashboards at her server.
	list, err = bob.dash.ListDashboards(ctx, connect.NewRequest(&monitorv1.ListDashboardsRequest{}))
	if err != nil || len(list.Msg.GetDashboards()) != 0 {
		t.Fatalf("bob ListDashboards: %v %v", err, list.Msg.GetDashboards())
	}
	stolen := &monitorv1.Dashboard{Id: dA.GetId(), Name: "pwned", ServerId: srvB}
	denied := map[string]func() error{
		"GetDashboard": func() error {
			_, err := bob.dash.GetDashboard(ctx, connect.NewRequest(&monitorv1.GetDashboardRequest{Id: dA.GetId()}))
			return err
		},
		"UpdateDashboard": func() error {
			_, err := bob.dash.UpdateDashboard(ctx, connect.NewRequest(&monitorv1.UpdateDashboardRequest{Dashboard: stolen}))
			return err
		},
		"DeleteDashboard": func() error {
			_, err := bob.dash.DeleteDashboard(ctx, connect.NewRequest(&monitorv1.DeleteDashboardRequest{Id: dA.GetId()}))
			return err
		},
		"CreateDashboard with Alice's server": func() error {
			_, err := bob.dash.CreateDashboard(ctx, connect.NewRequest(&monitorv1.CreateDashboardRequest{Dashboard: &monitorv1.Dashboard{
				Name: "x", ServerId: srvA, Widgets: []*monitorv1.Widget{statWidget("")},
			}}))
			return err
		},
		"CreateDashboard with a widget on Alice's server": func() error {
			_, err := bob.dash.CreateDashboard(ctx, connect.NewRequest(&monitorv1.CreateDashboardRequest{Dashboard: &monitorv1.Dashboard{
				Name: "x", Widgets: []*monitorv1.Widget{statWidget(srvA)},
			}}))
			return err
		},
	}
	for name, call := range denied {
		if code := codeOf(call()); code != connect.CodeNotFound {
			t.Errorf("bob %s: code %v, want not_found", name, code)
		}
	}
	got, err := alice.dash.GetDashboard(ctx, connect.NewRequest(&monitorv1.GetDashboardRequest{Id: dA.GetId()}))
	if err != nil || got.Msg.GetDashboard().GetName() != "Ops (renamed)" || got.Msg.GetDashboard().GetVersion() != 2 {
		t.Fatalf("alice's dashboard changed by bob: %v %v", err, got)
	}

	// Bob's own dashboard stays in his organization.
	mine, err := bob.dash.CreateDashboard(ctx, connect.NewRequest(&monitorv1.CreateDashboardRequest{Dashboard: &monitorv1.Dashboard{
		Name: "Bob's", Widgets: []*monitorv1.Widget{statWidget(srvB)},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	if n := countDashboards(t, alice); n != 1 {
		t.Fatalf("alice sees %d dashboards", n)
	}

	// Alice, invited to Bob's organization, sees Bob's dashboard only while acting there.
	if err := e.store.AddMember(ctx, bob.orgID, alice.userID, account.RoleMember); err != nil {
		t.Fatal(err)
	}
	aliceAtBob := e.as(alice, bob.orgID)
	if _, err := aliceAtBob.dash.GetDashboard(ctx, connect.NewRequest(&monitorv1.GetDashboardRequest{Id: mine.Msg.GetDashboard().GetId()})); err != nil {
		t.Fatalf("alice in bob's org: %v", err)
	}
	if _, err := aliceAtBob.dash.GetDashboard(ctx, connect.NewRequest(&monitorv1.GetDashboardRequest{Id: dA.GetId()})); codeOf(err) != connect.CodeNotFound {
		t.Fatalf("alice's own dashboard visible from bob's org: %v", err)
	}

	// The operator works in the organization it names.
	if n := countDashboards(t, e.operator("")); n != 0 {
		t.Fatalf("operator in the default organization sees %d dashboards", n)
	}
	if n := countDashboards(t, e.operator(alice.orgID.String())); n != 1 {
		t.Fatalf("operator in alice's organization sees %d dashboards", n)
	}

	// Stale versions are rejected; deleting her server clears the dashboard's default.
	stale := proto.Clone(dA).(*monitorv1.Dashboard)
	stale.Version = 1
	if _, err := alice.dash.UpdateDashboard(ctx, connect.NewRequest(&monitorv1.UpdateDashboardRequest{Dashboard: stale})); codeOf(err) != connect.CodeAborted {
		t.Fatalf("stale update: %v", err)
	}
	if _, err := alice.servers.DeleteServer(ctx, connect.NewRequest(&monitorv1.DeleteServerRequest{Id: srvA})); err != nil {
		t.Fatal(err)
	}
	got, err = alice.dash.GetDashboard(ctx, connect.NewRequest(&monitorv1.GetDashboardRequest{Id: dA.GetId()}))
	if err != nil || got.Msg.GetDashboard().GetServerId() != "" {
		t.Fatalf("after deleting the server: %v %v", err, got)
	}

	// Alice deletes her dashboard; deleting an organization deletes its dashboards.
	if _, err := alice.dash.DeleteDashboard(ctx, connect.NewRequest(&monitorv1.DeleteDashboardRequest{Id: dA.GetId()})); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pg.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, bob.orgID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.pg.QueryRow(ctx, `SELECT count(*) FROM dashboards`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("dashboards left: %d %v", left, err)
	}
}

func mustServer(t *testing.T, u *user, name string) string {
	t.Helper()
	res, err := u.servers.CreateServer(context.Background(), connect.NewRequest(&monitorv1.CreateServerRequest{Name: name}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.GetServer().GetId()
}

func countDashboards(t *testing.T, u *user) int {
	t.Helper()
	list, err := u.dash.ListDashboards(context.Background(), connect.NewRequest(&monitorv1.ListDashboardsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	return len(list.Msg.GetDashboards())
}
