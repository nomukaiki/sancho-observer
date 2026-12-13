package account

// OAuth scopes of grants to the Sancho MCP server and the monitor API (ADR 0008, ADR 0021).
// Web app sessions and the operator token are not limited by scopes; OAuth grants are
// (monitor.ScopeInterceptor).
const (
	// ScopeAnalyticsRead reads analytics, servers, token metadata, companion settings and dashboards.
	ScopeAnalyticsRead = "analytics:read"
	// ScopeDashboardsWrite creates, changes and deletes dashboards.
	ScopeDashboardsWrite = "dashboards:write"
	// ScopeServersWrite registers and changes MCP servers and their companion settings.
	ScopeServersWrite = "servers:write"
	// ScopeTokensWrite creates and revokes ingest tokens, and is the only scope under which
	// the API returns a token's secret.
	ScopeTokensWrite = "tokens:write"
)
