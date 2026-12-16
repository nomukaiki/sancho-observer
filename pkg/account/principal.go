// Package account implements organizations, memberships and the audit log, the caller of a
// monitor API request (Principal), operator authentication with SANCHO_ADMIN_TOKEN and the
// sancho.account.v1 AccountService. See docs/adr/0006-tenancy.md.
//
// Interactive sign-in (OpenID Connect providers, browser sessions) is not part of the
// engine: a distribution authenticates users in its own monitor.Options.Middleware and
// stores a Principal in the request context with WithPrincipal. See docs/open-core.md.
package account

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"
)

// DefaultOrgID is the organization that holds single-tenant data and the one the operator
// works in unless it names another with the X-Sancho-Org header. Created by Postgres
// migration 0002.
var DefaultOrgID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// Role of a user in an organization.
type Role string

const (
	RoleOwner  Role = "owner"
	RoleMember Role = "member"
)

// Principal is the authenticated caller of a monitor API request.
type Principal struct {
	// UserID is uuid.Nil for the operator.
	UserID uuid.UUID
	// Email must be an address the distribution has verified: invitations addressed to it
	// can be accepted by this principal.
	Email string
	// OrgID is the active organization: every request is scoped to it. uuid.Nil for a
	// signed-in user who belongs to no organization yet; such a principal can only call the
	// RPCs that get it into one (see RequireUser).
	OrgID uuid.UUID
	Role  Role
	// Operator is true for SANCHO_ADMIN_TOKEN callers (and for open single-tenant mode).
	Operator bool
	// Provider is how the user signed in, for example "google" or "github", if the
	// distribution's sign-in sets it. It is kept in OAuth grants (MCP clients, the CLI) and
	// reported by GetCurrentUser.
	Provider string

	IP        string
	UserAgent string
}

// IsOwner reports whether the caller may change organization settings.
func (p *Principal) IsOwner() bool { return p.Operator || p.Role == RoleOwner }

// Actor is the name recorded in the audit log.
func (p *Principal) Actor() string {
	if p.Operator {
		return "operator"
	}
	return p.Email
}

type principalKey struct{}

type pinnedKey struct{}

// WithOrgPinned marks a request whose organization is fixed by the address it was sent to
// (monitor.Options.PinOrganization): the client offers no organization switcher.
func WithOrgPinned(ctx context.Context) context.Context {
	return context.WithValue(ctx, pinnedKey{}, true)
}

// OrgPinned reports whether WithOrgPinned marked ctx.
func OrgPinned(ctx context.Context) bool {
	v, _ := ctx.Value(pinnedKey{}).(bool)
	return v
}

// WithPrincipal returns a context carrying p. Authentication middleware calls it.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the caller set by the authentication middleware.
func PrincipalFrom(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(*Principal)
	return p, ok && p != nil
}

// Require returns the caller or an Unauthenticated error.
func Require(ctx context.Context) (*Principal, error) {
	p, ok := PrincipalFrom(ctx)
	if !ok || p.OrgID == uuid.Nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("sign in required"))
	}
	return p, nil
}

// RequireUser returns the caller if it is a signed-in user (with or without an active
// organization) or the operator. Handlers that need a user to make a member check UserID.
func RequireUser(ctx context.Context) (*Principal, error) {
	p, ok := PrincipalFrom(ctx)
	if !ok || (p.UserID == uuid.Nil && !p.Operator) {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("sign in required"))
	}
	return p, nil
}

// RequireOwner returns the caller if it may change organization settings.
func RequireOwner(ctx context.Context) (*Principal, error) {
	p, err := Require(ctx)
	if err != nil {
		return nil, err
	}
	if !p.IsOwner() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only organization owners can do this"))
	}
	return p, nil
}
