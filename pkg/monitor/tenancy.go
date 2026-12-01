package monitor

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// Tenant isolation (ADR 0005).
//
// Every monitor RPC runs in the caller's active organization (account.Principal.OrgID):
//
//   - Requests that name an MCP server with a `server_id` field (analytics, events, the
//     live stream, token listing/creation) pass through TenantInterceptor, which rejects
//     servers of other organizations before the handler runs.
//   - ServerService, SettingsService and DashboardService handlers scope their SQL by
//     org_id themselves.
//
// TestEveryRPCIsTenantScoped fails when an RPC is added that is covered by neither.

// serverScoped is implemented by every request message with a `server_id` field.
type serverScoped interface{ GetServerId() string }

// errServerNotFound is returned for unknown servers and servers of other organizations
// alike, so callers cannot probe for ids that exist elsewhere.
var errServerNotFound = connect.NewError(connect.CodeNotFound, errors.New("server not found"))

// ServerChecker reports whether a server belongs to an organization.
type ServerChecker func(ctx context.Context, orgID, serverID uuid.UUID) (bool, error)

// PostgresServerChecker checks ownership in the control-plane database.
func PostgresServerChecker(pg *pgxpool.Pool) ServerChecker {
	return func(ctx context.Context, orgID, serverID uuid.UUID) (bool, error) {
		var ok bool
		err := pg.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_servers WHERE id = $1 AND org_id = $2)`, serverID, orgID).Scan(&ok)
		return ok, err
	}
}

// withoutOrganization lists the RPCs a signed-in user who belongs to no organization yet
// may call: they find out who they are and get into an organization. Their handlers use
// account.RequireUser and never touch tenant data of the (absent) active organization.
var withoutOrganization = map[string]bool{
	"/sancho.account.v1.AccountService/GetCurrentUser":     true,
	"/sancho.account.v1.AccountService/CreateOrganization": true,
	"/sancho.account.v1.AccountService/AcceptInvitation":   true,
}

// authorize checks a request message against the caller's organization.
func authorize(ctx context.Context, check ServerChecker, procedure string, msg any) error {
	if withoutOrganization[procedure] {
		_, err := account.RequireUser(ctx)
		return err
	}
	p, err := account.Require(ctx)
	if err != nil {
		return err
	}
	sm, ok := msg.(serverScoped)
	if !ok {
		return nil // handler scopes by org_id itself
	}
	id, err := uuid.Parse(sm.GetServerId())
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("server_id must be a UUID"))
	}
	owned, err := check(ctx, p.OrgID, id)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, errors.New("authorization check failed"))
	}
	if !owned {
		return errServerNotFound
	}
	return nil
}

// TenantInterceptor enforces that the caller is authenticated and that any server_id in a
// request (unary or the first message of a stream) belongs to the caller's organization.
func TenantInterceptor(check ServerChecker) connect.Interceptor {
	return &tenantInterceptor{check: check}
}

type tenantInterceptor struct{ check ServerChecker }

func (t *tenantInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if err := authorize(ctx, t.check, req.Spec().Procedure, req.Any()); err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (t *tenantInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (t *tenantInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if _, err := account.Require(ctx); err != nil {
			return err
		}
		return next(ctx, &checkedConn{StreamingHandlerConn: conn, ctx: ctx, check: t.check})
	}
}

// checkedConn authorizes every received message before the handler sees it.
type checkedConn struct {
	connect.StreamingHandlerConn
	ctx   context.Context
	check ServerChecker
}

func (c *checkedConn) Receive(msg any) error {
	if err := c.StreamingHandlerConn.Receive(msg); err != nil {
		return err
	}
	return authorize(c.ctx, c.check, c.Spec().Procedure, msg)
}
