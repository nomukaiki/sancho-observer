package monitor

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/reflect/protoreflect"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// orgScopedInHandler lists RPCs without a server_id field. Their handlers scope every query
// by the caller's org_id (servers.go, settings.go, dashboards.go); the integration test covers each one.
var orgScopedInHandler = map[string]bool{
	"sancho.monitor.v1.ServerService.CreateServer":             true,
	"sancho.monitor.v1.ServerService.ListServers":              true,
	"sancho.monitor.v1.ServerService.GetServer":                true,
	"sancho.monitor.v1.ServerService.UpdateServer":             true,
	"sancho.monitor.v1.ServerService.DeleteServer":             true,
	"sancho.monitor.v1.ServerService.RevokeToken":              true,
	"sancho.monitor.v1.SettingsService.GetStorageSettings":     true,
	"sancho.monitor.v1.SettingsService.UpdateStorageSettings":  true,
	"sancho.monitor.v1.SettingsService.GetBigQueryExport":      true,
	"sancho.monitor.v1.SettingsService.UpdateBigQueryExport":   true,
	"sancho.monitor.v1.DashboardService.ListDashboards":        true,
	"sancho.monitor.v1.DashboardService.GetDashboard":          true,
	"sancho.monitor.v1.DashboardService.CreateDashboard":       true,
	"sancho.monitor.v1.DashboardService.UpdateDashboard":       true,
	"sancho.monitor.v1.DashboardService.DeleteDashboard":       true,
	"sancho.monitor.v1.UsageService.GetUsage":                  true,
	"sancho.account.v1.AccountService.GetCurrentUser":          true,
	"sancho.account.v1.AccountService.UpdateOrganization":      true,
	"sancho.account.v1.AccountService.ListMembers":             true,
	"sancho.account.v1.AccountService.ListAuditEvents":         true,
	"sancho.account.v1.AccountService.CreateOrganization":      true,
	"sancho.account.v1.AccountService.RemoveMember":            true,
	"sancho.account.v1.AccountService.CreateInvitation":        true,
	"sancho.account.v1.AccountService.ListInvitations":         true,
	"sancho.account.v1.AccountService.RevokeInvitation":        true,
	"sancho.account.v1.AccountService.AcceptInvitation":        true,
	"sancho.account.v1.AccountService.SetMemberRole":           true,
	"sancho.account.v1.AccountService.LeaveOrganization":       true,
	"sancho.account.v1.AccountService.GetJoinLink":             true,
	"sancho.account.v1.AccountService.SetJoinLink":             true,
	"sancho.monitor.v1.ResearchService.GetResearchSettings":    true,
	"sancho.monitor.v1.ResearchService.UpdateResearchSettings": true,
	"sancho.monitor.v1.ResearchService.ListSurveyLibrary":      true,
}

// TestEveryRPCIsTenantScoped fails when an RPC is added to the monitor API that neither
// carries a server_id (checked by TenantInterceptor) nor is reviewed as org-scoped above.
func TestEveryRPCIsTenantScoped(t *testing.T) {
	files := []protoreflect.FileDescriptor{
		monitorv1.File_sancho_monitor_v1_servers_proto, monitorv1.File_sancho_monitor_v1_analytics_proto,
		monitorv1.File_sancho_monitor_v1_live_proto, monitorv1.File_sancho_monitor_v1_settings_proto,
		monitorv1.File_sancho_monitor_v1_dashboards_proto, monitorv1.File_sancho_monitor_v1_signals_proto,
		monitorv1.File_sancho_monitor_v1_companion_proto, monitorv1.File_sancho_monitor_v1_usage_proto, monitorv1.File_sancho_monitor_v1_experiments_proto, monitorv1.File_sancho_monitor_v1_research_proto,
		accountv1.File_sancho_account_v1_account_proto,
	}
	n := 0
	for _, f := range files {
		for i := 0; i < f.Services().Len(); i++ {
			svc := f.Services().Get(i)
			for j := 0; j < svc.Methods().Len(); j++ {
				m := svc.Methods().Get(j)
				n++
				full := string(svc.FullName()) + "." + string(m.Name())
				fd := m.Input().Fields().ByName("server_id")
				hasServerID := fd != nil && fd.Kind() == protoreflect.StringKind && !fd.IsList()
				if hasServerID == orgScopedInHandler[full] {
					t.Errorf("%s: server_id field=%v, listed as handler-scoped=%v; exactly one must hold", full, hasServerID, orgScopedInHandler[full])
				}
				// Any other field that looks like a reference to tenant data needs review.
				for k := 0; k < m.Input().Fields().Len(); k++ {
					name := string(m.Input().Fields().Get(k).Name())
					if name != "server_id" && (name == "server_ids" || name == "org_id" || name == "organization_id") {
						t.Errorf("%s: field %s is not covered by the tenant checks", full, name)
					}
				}
			}
		}
	}
	if n < 28 {
		t.Fatalf("only %d methods found", n)
	}
}

func TestAuthorize(t *testing.T) {
	orgA, orgB, srvA := uuid.New(), uuid.New(), uuid.New()
	check := func(_ context.Context, org, srv uuid.UUID) (bool, error) { return org == orgA && srv == srvA, nil }
	msg := &monitorv1.ListEventsRequest{ServerId: srvA.String()}

	code := func(err error) connect.Code {
		var ce *connect.Error
		if errors.As(err, &ce) {
			return ce.Code()
		}
		return 0
	}
	if err := authorize(context.Background(), check, "", msg); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("no principal: %v", err)
	}
	ctxA := account.WithPrincipal(context.Background(), &account.Principal{OrgID: orgA})
	ctxB := account.WithPrincipal(context.Background(), &account.Principal{OrgID: orgB})
	if err := authorize(ctxA, check, "", msg); err != nil {
		t.Fatalf("owner denied: %v", err)
	}
	if err := authorize(ctxB, check, "", msg); code(err) != connect.CodeNotFound {
		t.Fatalf("other org must get not found: %v", err)
	}
	if err := authorize(ctxA, check, "", &monitorv1.ListEventsRequest{ServerId: "x"}); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
	if err := authorize(ctxB, check, "", &monitorv1.ListServersRequest{}); err != nil {
		t.Fatalf("unscoped message must pass to handler: %v", err)
	}

	// A signed-in user without an organization reaches only the onboarding RPCs.
	ctxNoOrg := account.WithPrincipal(context.Background(), &account.Principal{UserID: uuid.New(), Email: "a@example.com"})
	if err := authorize(ctxNoOrg, check, "", &monitorv1.ListServersRequest{}); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("org-less user must not reach tenant RPCs: %v", err)
	}
	for proc := range withoutOrganization {
		if err := authorize(ctxNoOrg, check, proc, &monitorv1.ListServersRequest{}); err != nil {
			t.Fatalf("%s: org-less user denied: %v", proc, err)
		}
		if err := authorize(context.Background(), check, proc, &monitorv1.ListServersRequest{}); code(err) != connect.CodeUnauthenticated {
			t.Fatalf("%s: no principal: %v", proc, err)
		}
	}
}
