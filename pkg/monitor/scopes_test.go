package monitor

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/reflect/protoreflect"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
)

// TestEveryRPCHasAScope makes sure a new RPC is classified for OAuth grants: either it needs
// a scope (procedureScopes) or it stays web-only.
func TestEveryRPCHasAScope(t *testing.T) {
	files := []protoreflect.FileDescriptor{
		monitorv1.File_sancho_monitor_v1_servers_proto, monitorv1.File_sancho_monitor_v1_analytics_proto,
		monitorv1.File_sancho_monitor_v1_live_proto, monitorv1.File_sancho_monitor_v1_settings_proto,
		monitorv1.File_sancho_monitor_v1_dashboards_proto, monitorv1.File_sancho_monitor_v1_signals_proto,
		monitorv1.File_sancho_monitor_v1_companion_proto, monitorv1.File_sancho_monitor_v1_usage_proto, monitorv1.File_sancho_monitor_v1_experiments_proto, monitorv1.File_sancho_monitor_v1_research_proto,
		accountv1.File_sancho_account_v1_account_proto,
	}
	seen := map[string]bool{}
	for _, f := range files {
		for i := 0; i < f.Services().Len(); i++ {
			svc := f.Services().Get(i)
			for j := 0; j < svc.Methods().Len(); j++ {
				p := "/" + string(svc.FullName()) + "/" + string(svc.Methods().Get(j).Name())
				seen[p] = true
				_, scoped := procedureScopes[p]
				if scoped == webOnly[p] {
					t.Errorf("%s: listed in procedureScopes=%v, webOnly=%v; exactly one must hold", p, scoped, webOnly[p])
				}
			}
		}
	}
	for p := range procedureScopes {
		if !seen[p] {
			t.Errorf("procedureScopes lists unknown RPC %s", p)
		}
	}
}

func TestScopeInterceptor(t *testing.T) {
	grant := func(scopes ...string) context.Context {
		return oauth.WithGrant(context.Background(), &oauth.Grant{Scopes: scopes})
	}
	si := &scopeInterceptor{extra: map[string]string{"/x.v1.Plans/Get": ""}}
	cases := []struct {
		name      string
		ctx       context.Context
		procedure string
		msg       any
		ok        bool
	}{
		{"web session", context.Background(), "/sancho.monitor.v1.SettingsService/UpdateStorageSettings", nil, true},
		{"read with scope", grant(account.ScopeAnalyticsRead), "/sancho.monitor.v1.AnalyticsService/GetOverview", nil, true},
		{"read without scope", grant(account.ScopeTokensWrite), "/sancho.monitor.v1.AnalyticsService/GetOverview", nil, false},
		{"token without tokens:write", grant(account.ScopeAnalyticsRead, account.ScopeServersWrite), "/sancho.monitor.v1.ServerService/CreateToken", nil, false},
		{"token with tokens:write", grant(account.ScopeTokensWrite), "/sancho.monitor.v1.ServerService/RevokeToken", nil, true},
		{"register with token needs tokens:write", grant(account.ScopeServersWrite), "/sancho.monitor.v1.ServerService/CreateServer", &monitorv1.CreateServerRequest{Name: "s"}, false},
		{"register without token", grant(account.ScopeServersWrite), "/sancho.monitor.v1.ServerService/CreateServer", &monitorv1.CreateServerRequest{Name: "s", WithoutToken: true}, true},
		{"register with both", grant(account.ScopeServersWrite, account.ScopeTokensWrite), "/sancho.monitor.v1.ServerService/CreateServer", &monitorv1.CreateServerRequest{Name: "s"}, true},
		{"web-only RPC", grant(account.ScopeAnalyticsRead, account.ScopeServersWrite, account.ScopeTokensWrite, account.ScopeDashboardsWrite), "/sancho.account.v1.AccountService/CreateInvitation", nil, false},
		{"whoami", grant(), "/sancho.account.v1.AccountService/GetCurrentUser", nil, true},
		{"distribution RPC listed", grant(), "/x.v1.Plans/Get", nil, true},
		{"distribution RPC unlisted", grant(account.ScopeAnalyticsRead), "/x.v1.Plans/Set", nil, false},
	}
	for _, c := range cases {
		err := si.check(c.ctx, c.procedure, c.msg)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.name, err, c.ok)
		}
		if err != nil && connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s: code %v", c.name, connect.CodeOf(err))
		}
	}
}
