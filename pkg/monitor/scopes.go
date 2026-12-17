package monitor

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
)

// OAuth scopes (ADR 0021).
//
// Callers with an OAuth grant in their context (oauth.WithGrant) are the Sancho MCP server's
// tools and the command-line client. They may only call the RPCs listed in procedureScopes,
// and only with the scope listed there. Web app sessions and the operator token carry no
// grant and are limited by their role alone.
//
// TestEveryRPCHasAScope fails when an RPC is added without an entry.

// procedureScopes maps each RPC to the scope an OAuth grant needs; "" means any grant.
// RPCs that are missing (settings, members, invitations, organizations) are not available
// to OAuth clients at all.
var procedureScopes = map[string]string{
	"/sancho.monitor.v1.ServerService/CreateServer": account.ScopeServersWrite, // + tokens:write unless without_token
	"/sancho.monitor.v1.ServerService/ListServers":  account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.ServerService/GetServer":    account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.ServerService/UpdateServer": account.ScopeServersWrite,
	"/sancho.monitor.v1.ServerService/DeleteServer": account.ScopeServersWrite,
	"/sancho.monitor.v1.ServerService/CreateToken":  account.ScopeTokensWrite,
	"/sancho.monitor.v1.ServerService/ListTokens":   account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.ServerService/RevokeToken":  account.ScopeTokensWrite,

	"/sancho.monitor.v1.AnalyticsService/GetOverview":        account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/GetTimeSeries":      account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/GetBreakdown":       account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/GetCatalogUsage":    account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/GetToolTransitions": account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/GetToolUsability":   account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/ListEvents":         account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/GetSessionOutcomes": account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/ListSessions":       account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.AnalyticsService/ListSessionEvents":  account.ScopeAnalyticsRead,

	"/sancho.monitor.v1.SignalsService/GetClientCapabilities": account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.SignalsService/GetFeedbackSummary":    account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.SignalsService/ListFeedback":          account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.SignalsService/GetAgentFeedback":      account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.SignalsService/GetImprovementBrief":   account.ScopeAnalyticsRead,

	"/sancho.monitor.v1.CompanionService/GetCompanionConfig":    account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.CompanionService/UpdateCompanionConfig": account.ScopeServersWrite,

	// Agents plan, start and conclude experiments within the server's agent access setting
	// (ADR 0023), which only people change (UpdateExperimentSettings is web-only).
	"/sancho.monitor.v1.ExperimentService/PlanExperiment":        account.ScopeServersWrite,
	"/sancho.monitor.v1.ExperimentService/StartExperiment":       account.ScopeServersWrite,
	"/sancho.monitor.v1.ExperimentService/GetExperiment":         account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.ExperimentService/ListExperiments":       account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.ExperimentService/ConcludeExperiment":    account.ScopeServersWrite,
	"/sancho.monitor.v1.ExperimentService/GetExperimentSettings": account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.ResearchService/GetResearchSettings":     account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.ResearchService/ListSurveyLibrary":       account.ScopeAnalyticsRead,

	"/sancho.monitor.v1.LiveService/StreamEvents": account.ScopeAnalyticsRead,

	"/sancho.monitor.v1.DashboardService/ListDashboards":  account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.DashboardService/GetDashboard":    account.ScopeAnalyticsRead,
	"/sancho.monitor.v1.DashboardService/CreateDashboard": account.ScopeDashboardsWrite,
	"/sancho.monitor.v1.DashboardService/UpdateDashboard": account.ScopeDashboardsWrite,
	"/sancho.monitor.v1.DashboardService/DeleteDashboard": account.ScopeDashboardsWrite,

	"/sancho.monitor.v1.UsageService/GetUsage": account.ScopeAnalyticsRead,

	"/sancho.account.v1.AccountService/GetCurrentUser": "",
}

// webOnly lists the RPCs deliberately unavailable to OAuth grants (checked by tests).
var webOnly = map[string]bool{
	"/sancho.monitor.v1.SettingsService/GetStorageSettings":         true,
	"/sancho.monitor.v1.SettingsService/UpdateStorageSettings":      true,
	"/sancho.monitor.v1.SettingsService/GetBigQueryExport":          true,
	"/sancho.monitor.v1.SettingsService/UpdateBigQueryExport":       true,
	"/sancho.account.v1.AccountService/UpdateOrganization":          true,
	"/sancho.account.v1.AccountService/ListMembers":                 true,
	"/sancho.account.v1.AccountService/ListAuditEvents":             true,
	"/sancho.account.v1.AccountService/CreateOrganization":          true,
	"/sancho.account.v1.AccountService/RemoveMember":                true,
	"/sancho.account.v1.AccountService/CreateInvitation":            true,
	"/sancho.account.v1.AccountService/ListInvitations":             true,
	"/sancho.account.v1.AccountService/RevokeInvitation":            true,
	"/sancho.account.v1.AccountService/AcceptInvitation":            true,
	"/sancho.account.v1.AccountService/SetMemberRole":               true,
	"/sancho.account.v1.AccountService/LeaveOrganization":           true,
	"/sancho.account.v1.AccountService/GetJoinLink":                 true,
	"/sancho.account.v1.AccountService/SetJoinLink":                 true,
	"/sancho.monitor.v1.ExperimentService/UpdateExperimentSettings": true,
	"/sancho.monitor.v1.ResearchService/UpdateResearchSettings":     true,
}

// ScopeInterceptor limits callers with an OAuth grant to the RPCs and scopes in
// procedureScopes, plus extra (procedures of services a distribution registers). NewHandler
// always installs it after the tenant check.
func ScopeInterceptor(extra map[string]string) connect.Interceptor {
	return &scopeInterceptor{extra: extra}
}

type scopeInterceptor struct{ extra map[string]string }

func (s *scopeInterceptor) check(ctx context.Context, procedure string, msg any) error {
	g, ok := oauth.GrantFrom(ctx)
	if !ok {
		return nil
	}
	need, known := procedureScopes[procedure]
	if !known {
		need, known = s.extra[procedure]
	}
	if !known {
		return connect.NewError(connect.CodePermissionDenied, errors.New("not available with an OAuth access token; use the web app"))
	}
	if need != "" && !g.HasScope(need) {
		return missingScope(need)
	}
	if cs, ok := msg.(*monitorv1.CreateServerRequest); ok && !cs.GetWithoutToken() && !g.HasScope(account.ScopeTokensWrite) {
		return missingScope(account.ScopeTokensWrite)
	}
	return nil
}

func missingScope(scope string) error {
	return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("insufficient_scope: this needs the %s scope; sign in again and approve it", scope))
}

func (s *scopeInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if err := s.check(ctx, req.Spec().Procedure, req.Any()); err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (s *scopeInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (s *scopeInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if err := s.check(ctx, conn.Spec().Procedure, nil); err != nil {
			return err
		}
		return next(ctx, conn)
	}
}
