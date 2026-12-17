package account

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Hooks let a distribution that hosts many teams (organizations) shape how a team looks and
// is managed, without changing the engine's tenancy (ADR 0025). Every field is optional; the
// zero value keeps a self-hosted deployment's behaviour.
type Hooks struct {
	// TeamAddress returns the organization's own web address, for example
	// https://acme.example.com (GetCurrentUserResponse.team_address).
	TeamAddress func(ctx context.Context, orgID uuid.UUID) string
	// TeamSettingsURL returns where the organization's name, address and logo are managed.
	// When it returns a URL, Settings > Team is read-only with a "Manage team" link for owners,
	// and UpdateOrganization fails with FAILED_PRECONDITION.
	TeamSettingsURL func(ctx context.Context, orgID uuid.UUID) string
	// TeamIconURL returns the URL of the organization's square logo, or "".
	TeamIconURL func(ctx context.Context, orgID uuid.UUID) string
	// AccountMenu returns what the deployment adds to the menu under a signed-in person's
	// name (their other teams, links such as "Create a team"). It runs on every page load:
	// keep it cheap. A nil result adds nothing.
	AccountMenu func(ctx context.Context, p *Principal) (*Menu, error)
	// Invitations takes over the organization's invitations (Settings > People).
	Invitations Invitations
	// MemberRemoved runs inside the transaction that removes userID from orgID (RemoveMember,
	// LeaveOrganization), after the membership is deleted, so the deployment can end the
	// person's sessions in that organization and anything else it keeps for them there.
	MemberRemoved func(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error
	// StorageQuota returns the organization's storage limit (nil: none). It runs on every page
	// load: keep it cheap.
	StorageQuota func(ctx context.Context, orgID uuid.UUID) (*StorageQuota, error)
}

// StorageQuota is a storage limit set by a distribution (ADR 0026). The engine shows it and
// enforces nothing; a distribution enforces it at ingest (collector.Identity.Discard).
type StorageQuota struct {
	LimitBytes uint64
	// UsedBytes counts against the limit when it is shared beyond this organization; 0 means
	// the organization's own storage.
	UsedBytes uint64
	Label     string
	// Detail is one line on how the limit is made up.
	Detail   string
	URL      string
	URLLabel string
	// Notice is shown as a banner on every page while set.
	Notice string
}

// Menu is a distribution's additions to the person's menu.
type Menu struct {
	// Teams the person belongs to; the menu lists them under "Switch team" when there are
	// several.
	Teams []MenuTeam
	// Links, in order.
	Links []MenuLink
	// TopLink, if set, is also shown in the top bar.
	TopLink *MenuLink
}

// MenuTeam is a team in the person's menu.
type MenuTeam struct {
	Name    string
	URL     string
	Role    Role
	Current bool
	IconURL string
}

// MenuLink is a link in the person's menu.
type MenuLink struct {
	Label string
	URL   string
}

// Invitations lets a distribution handle an organization's invitations itself, for example
// to send people to its own sign-in. The engine checks that the caller is an owner of the
// active organization before calling Create, Revoke, GetJoinLink and SetJoinLink.
type Invitations interface {
	// List returns the organization's pending invitations.
	List(ctx context.Context, orgID uuid.UUID) ([]Invitation, error)
	// Create invites a verified e-mail address (already normalized) with a role and returns
	// the invitation with the link to send in Invitation.URL. Return connect errors.
	Create(ctx context.Context, p *Principal, email string, role Role) (Invitation, error)
	// Revoke withdraws a pending invitation of p's organization; unknown ids are NOT_FOUND.
	Revoke(ctx context.Context, p *Principal, id string) error
}

// JoinLinks is implemented by an Invitations that also offers a join link per organization.
type JoinLinks interface {
	// GetJoinLink returns the organization's join link (nil: none), the domain a new link
	// starts with, and why a link cannot be made ("" when it can).
	GetJoinLink(ctx context.Context, p *Principal) (link *JoinLink, defaultDomain, unavailable string, err error)
	// SetJoinLink creates, changes or turns off the join link.
	SetJoinLink(ctx context.Context, p *Principal, u JoinLinkUpdate) (*JoinLink, error)
}

// Invitation is a pending invitation handled by a distribution.
type Invitation struct {
	ID      string
	Email   string
	Role    Role
	Inviter string
	Created time.Time
	Expires time.Time
	// URL is the link the invitee opens.
	URL string
	// Emailed is when the link was e-mailed to the invitee; zero: not e-mailed.
	Emailed time.Time
}

// JoinLink lets people with a verified address at one of Domains join as members.
type JoinLink struct {
	URL     string
	Domains []string
	Creator string
	Created time.Time
}

// JoinLinkUpdate is a change to the join link.
type JoinLinkUpdate struct {
	Enabled     bool
	Domains     []string
	KeepAddress bool
}

// WithHooks sets the distribution's team hooks and returns s.
func (s *Service) WithHooks(h Hooks) *Service {
	s.hooks = h
	return s
}
