package account

import (
	"context"
	"errors"
	"net/mail"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
)

// Organizations created by users, members and invitations (ADR 0009).

// ErrCreateOrganizationDisabled is returned by CreateOrganization unless the deployment
// enables it (monitor.Options.AllowCreateOrganization).
var ErrCreateOrganizationDisabled = connect.NewError(connect.CodePermissionDenied,
	errors.New("this deployment has a single organization; rename it in Settings"))

// InvitationTTL is how long an invitation can be accepted.
const InvitationTTL = 14 * 24 * time.Hour

// DefaultEventRetentionDays and DefaultRollupRetentionDays are the retention of a new
// organization (the organizations table defaults), lowered to the Limits maximum if any.
const (
	DefaultEventRetentionDays  = 30
	DefaultRollupRetentionDays = 400
)

// Limits lets a distribution enforce quotas (for example plan limits) on organizations and
// members inside the engine's transactions. Nil means no quotas.
type Limits interface {
	// CheckCreateOrganization runs in the transaction that creates an organization for
	// userID, after the user's row is locked FOR UPDATE.
	CheckCreateOrganization(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error
	// CheckInvite runs in the transaction that creates an invitation, after the
	// organization row is locked FOR UPDATE. An open invitation holds a seat: accepting it
	// is not checked again.
	CheckInvite(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
	// MaxRetention returns the organization's maximum event and rollup retention in days
	// (<= 0: the storage-wide maximum). For a new organization it is called before the
	// organization is committed. monitor.Limits has the same method.
	MaxRetention(ctx context.Context, orgID uuid.UUID) (eventDays, rollupDays int, err error)
}

// NormalizeEmail lower-cases and validates a bare e-mail address.
func NormalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || len(email) > 320 || !strings.Contains(email[strings.LastIndexByte(email, '@')+1:], ".") {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("enter a valid e-mail address"))
	}
	return email, nil
}

func roleFromProto(r accountv1.Role) Role {
	if r == accountv1.Role_ROLE_OWNER {
		return RoleOwner
	}
	return RoleMember
}

func (s *Service) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.store.pg.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) CreateOrganization(ctx context.Context, req *connect.Request[accountv1.CreateOrganizationRequest]) (*connect.Response[accountv1.CreateOrganizationResponse], error) {
	p, err := RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	if !s.allowCreate {
		return nil, ErrCreateOrganizationDisabled
	}
	if p.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the operator has no user to own an organization"))
	}
	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" || len(name) > 100 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required (max 100 characters)"))
	}
	id := uuid.New()
	eventDays, rollupDays := DefaultEventRetentionDays, DefaultRollupRetentionDays
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var locked uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id = $1 AND disabled_at IS NULL FOR UPDATE`, p.UserID).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeUnauthenticated, errors.New("sign in required"))
			}
			return err
		}
		if s.limits != nil {
			if err := s.limits.CheckCreateOrganization(ctx, tx, p.UserID); err != nil {
				return err
			}
			maxEvents, maxRollups, err := s.limits.MaxRetention(ctx, id)
			if err != nil {
				return err
			}
			eventDays, rollupDays = lower(eventDays, maxEvents), lower(rollupDays, maxRollups)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO organizations (id, name, event_retention_days, rollup_retention_days) VALUES ($1, $2, $3, $4)`,
			id, name, eventDays, rollupDays); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO memberships (org_id, user_id, role) VALUES ($1, $2, 'owner')`, id, p.UserID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := s.store.Audit(ctx, AuditEntry{OrgID: id, UserID: p.UserID, Actor: p.Actor(), Action: "org.create",
		TargetType: "organization", TargetID: id.String(), IP: p.IP, UserAgent: p.UserAgent, Details: map[string]string{"name": name}}); err != nil {
		s.store.log.Error("audit", "err", err, "action", "org.create")
	}
	org, err := s.store.Org(ctx, id)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&accountv1.CreateOrganizationResponse{Organization: orgProto(org)}), nil
}

// lower returns min(v, max), where max <= 0 means no maximum.
func lower(v, max int) int {
	if max > 0 && max < v {
		return max
	}
	return v
}

func (s *Service) RemoveMember(ctx context.Context, req *connect.Request[accountv1.RemoveMemberRequest]) (*connect.Response[accountv1.RemoveMemberResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	userID, err := uuid.Parse(req.Msg.GetUserId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("user_id must be a UUID"))
	}
	email, err := s.removeMember(ctx, p.OrgID, userID)
	if err != nil {
		return nil, err
	}
	s.store.Record(ctx, "member.remove", "user", userID.String(), map[string]string{"email": email})
	return connect.NewResponse(&accountv1.RemoveMemberResponse{}), nil
}

func (s *Service) LeaveOrganization(ctx context.Context, _ *connect.Request[accountv1.LeaveOrganizationRequest]) (*connect.Response[accountv1.LeaveOrganizationResponse], error) {
	p, err := Require(ctx)
	if err != nil {
		return nil, err
	}
	if p.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the operator is not a member"))
	}
	if _, err := s.removeMember(ctx, p.OrgID, p.UserID); err != nil {
		return nil, err
	}
	s.store.Record(ctx, "member.leave", "user", p.UserID.String(), map[string]string{"email": p.Email})
	return connect.NewResponse(&accountv1.LeaveOrganizationResponse{}), nil
}

var errLastOwner = connect.NewError(connect.CodeFailedPrecondition, errors.New("a team needs at least one admin: make someone else an admin first"))

// lockMember locks the organization row and returns the member's role and e-mail.
func lockMember(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) (Role, string, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`, orgID); err != nil {
		return "", "", err
	}
	var role, email string
	err := tx.QueryRow(ctx, `SELECT m.role, u.email FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.org_id = $1 AND m.user_id = $2`, orgID, userID).Scan(&role, &email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", connect.NewError(connect.CodeNotFound, errors.New("member not found"))
	}
	return Role(role), email, err
}

// otherOwners counts the owners of orgID other than userID (organization row locked).
func otherOwners(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE org_id = $1 AND role = 'owner' AND user_id <> $2`, orgID, userID).Scan(&n)
	return n, err
}

// removeMember removes userID from orgID and, in the same transaction, everything that let
// them act in it: OAuth grants (MCP clients, the CLI) and pending device approvals, the
// invitations they sent, and whatever the distribution keeps (Hooks.MemberRemoved, e.g.
// sessions). Servers, tokens and dashboards belong to the organization and stay.
func (s *Service) removeMember(ctx context.Context, orgID, userID uuid.UUID) (email string, err error) {
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		role, e, err := lockMember(ctx, tx, orgID, userID)
		if err != nil {
			return err
		}
		email = e
		if role == RoleOwner {
			n, err := otherOwners(ctx, tx, orgID, userID)
			if err != nil {
				return err
			}
			if n == 0 {
				return errLastOwner
			}
		}
		sub := userID.String()
		for _, q := range []string{
			`DELETE FROM memberships WHERE org_id = $1 AND user_id = $2::uuid`,
			`UPDATE oauth_tokens SET revoked_at = now() WHERE org_id = $1 AND identity->>'sub' = $2 AND revoked_at IS NULL`,
			`DELETE FROM oauth_codes WHERE org_id = $1 AND identity->>'sub' = $2`,
			`DELETE FROM oauth_device_codes WHERE org_id = $1 AND identity->>'sub' = $2`,
			`UPDATE org_invitations SET revoked_at = now() WHERE org_id = $1 AND invited_by = $2::uuid AND accepted_at IS NULL AND revoked_at IS NULL`,
		} {
			if _, err := tx.Exec(ctx, q, orgID, sub); err != nil {
				return err
			}
		}
		if s.hooks.MemberRemoved != nil {
			return s.hooks.MemberRemoved(ctx, tx, orgID, userID)
		}
		return nil
	})
	return email, err
}

func (s *Service) SetMemberRole(ctx context.Context, req *connect.Request[accountv1.SetMemberRoleRequest]) (*connect.Response[accountv1.SetMemberRoleResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	userID, err := uuid.Parse(req.Msg.GetUserId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("user_id must be a UUID"))
	}
	var role Role
	switch req.Msg.GetRole() {
	case accountv1.Role_ROLE_OWNER:
		role = RoleOwner
	case accountv1.Role_ROLE_MEMBER:
		role = RoleMember
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("role must be ROLE_OWNER or ROLE_MEMBER"))
	}
	var email string
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		cur, e, err := lockMember(ctx, tx, p.OrgID, userID)
		if err != nil {
			return err
		}
		email = e
		if cur == role {
			return nil
		}
		if cur == RoleOwner {
			n, err := otherOwners(ctx, tx, p.OrgID, userID)
			if err != nil {
				return err
			}
			if n == 0 {
				return errLastOwner
			}
		}
		_, err = tx.Exec(ctx, `UPDATE memberships SET role = $3 WHERE org_id = $1 AND user_id = $2`, p.OrgID, userID, string(role))
		return err
	})
	if err != nil {
		return nil, err
	}
	s.store.Record(ctx, "member.role", "user", userID.String(), map[string]string{"email": email, "role": string(role)})
	m, err := s.member(ctx, p.OrgID, userID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&accountv1.SetMemberRoleResponse{Member: m}), nil
}

const memberColumns = `u.id::text, u.email, u.name, u.picture_url, u.created_at, m.role, m.created_at`

func scanMember(row pgx.Row) (*accountv1.Member, error) {
	u := &accountv1.User{}
	var created, joined time.Time
	var role string
	if err := row.Scan(&u.Id, &u.Email, &u.Name, &u.PictureUrl, &created, &role, &joined); err != nil {
		return nil, err
	}
	u.CreateTime = timestamppb.New(created)
	return &accountv1.Member{User: u, Role: roleProto(Role(role)), JoinTime: timestamppb.New(joined)}, nil
}

func (s *Service) member(ctx context.Context, orgID, userID uuid.UUID) (*accountv1.Member, error) {
	return scanMember(s.store.pg.QueryRow(ctx, `SELECT `+memberColumns+` FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.org_id = $1 AND m.user_id = $2`, orgID, userID))
}

const invitationColumns = `i.id, i.email, i.role, i.inviter, i.created_at, i.expires_at, i.emailed_at, o.id, o.name, o.created_at`

func scanInvitation(row pgx.Row) (*accountv1.Invitation, error) {
	inv := &accountv1.Invitation{}
	var id uuid.UUID
	var role string
	var created, expires time.Time
	var emailed *time.Time
	var o Org
	if err := row.Scan(&id, &inv.Email, &role, &inv.Inviter, &created, &expires, &emailed, &o.ID, &o.Name, &o.Created); err != nil {
		return nil, err
	}
	if emailed != nil {
		inv.EmailTime = timestamppb.New(*emailed)
	}
	inv.Id, inv.Role = id.String(), roleProto(Role(role))
	inv.CreateTime, inv.ExpireTime = timestamppb.New(created), timestamppb.New(expires)
	inv.Organization = orgProto(&o)
	return inv, nil
}

// withURL sets the shareable link of invitations listed to an owner of their organization.
func (s *Service) withURL(invs ...*accountv1.Invitation) {
	if s.invitationURL == nil {
		return
	}
	for _, inv := range invs {
		if id, err := uuid.Parse(inv.GetId()); err == nil {
			inv.Url = s.invitationURL(id)
		}
	}
}

func (s *Service) queryInvitations(ctx context.Context, where string, arg any) ([]*accountv1.Invitation, error) {
	rows, err := s.store.pg.Query(ctx, `SELECT `+invitationColumns+` FROM org_invitations i JOIN organizations o ON o.id = i.org_id
		WHERE `+where+` AND i.accepted_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > $2 AND o.disabled_at IS NULL
		ORDER BY i.created_at DESC`, arg, s.now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*accountv1.Invitation
	for rows.Next() {
		inv, err := scanInvitation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// invitationsFor lists the open invitations addressed to email, except to organizations the
// user already belongs to.
func (s *Service) invitationsFor(ctx context.Context, email string) ([]*accountv1.Invitation, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, nil
	}
	invs, err := s.queryInvitations(ctx, `i.email = $1 AND NOT EXISTS (SELECT 1 FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.org_id = i.org_id AND lower(u.email) = i.email)`, email)
	for _, inv := range invs {
		inv.EmailTime = nil // for the inviting organization's owners only
	}
	return invs, err
}

func (s *Service) CreateInvitation(ctx context.Context, req *connect.Request[accountv1.CreateInvitationRequest]) (*connect.Response[accountv1.CreateInvitationResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	email, err := NormalizeEmail(req.Msg.GetEmail())
	if err != nil {
		return nil, err
	}
	role := roleFromProto(req.Msg.GetRole())
	if s.hooks.Invitations != nil {
		inv, err := s.hooks.Invitations.Create(ctx, p, email, role)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&accountv1.CreateInvitationResponse{Invitation: s.hookInvitation(ctx, p, inv)}), nil
	}
	id := uuid.New()
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`, p.OrgID); err != nil {
			return err
		}
		var member bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM memberships m JOIN users u ON u.id = m.user_id
			WHERE m.org_id = $1 AND lower(u.email) = $2)`, p.OrgID, email).Scan(&member); err != nil {
			return err
		}
		if member {
			return connect.NewError(connect.CodeAlreadyExists, errors.New(email+" is already a member"))
		}
		// A new invitation replaces the open one (which then frees its seat before the check).
		if _, err := tx.Exec(ctx, `UPDATE org_invitations SET revoked_at = now()
			WHERE org_id = $1 AND email = $2 AND accepted_at IS NULL AND revoked_at IS NULL`, p.OrgID, email); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE org_invitations SET revoked_at = now()
			WHERE org_id = $1 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at <= $2`, p.OrgID, s.now()); err != nil {
			return err
		}
		if s.limits != nil {
			if err := s.limits.CheckInvite(ctx, tx, p.OrgID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO org_invitations (id, org_id, email, role, invited_by, inviter, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, p.OrgID, email, string(role), nullUUID(p.UserID), trunc(p.Actor(), 320), s.now().Add(InvitationTTL))
		return err
	})
	if err != nil {
		return nil, err
	}
	s.store.Record(ctx, "invitation.create", "invitation", id.String(), map[string]string{"email": email, "role": string(role)})
	inv, err := scanInvitation(s.store.pg.QueryRow(ctx, `SELECT `+invitationColumns+` FROM org_invitations i
		JOIN organizations o ON o.id = i.org_id WHERE i.id = $1`, id))
	if err != nil {
		return nil, err
	}
	s.withURL(inv)
	s.emailInvitation(ctx, inv)
	return connect.NewResponse(&accountv1.CreateInvitationResponse{Invitation: inv}), nil
}

func (s *Service) ListInvitations(ctx context.Context, _ *connect.Request[accountv1.ListInvitationsRequest]) (*connect.Response[accountv1.ListInvitationsResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	if s.hooks.Invitations != nil {
		list, err := s.hooks.Invitations.List(ctx, p.OrgID)
		if err != nil {
			return nil, err
		}
		res := &accountv1.ListInvitationsResponse{}
		for _, inv := range list {
			res.Invitations = append(res.Invitations, s.hookInvitation(ctx, p, inv))
		}
		return connect.NewResponse(res), nil
	}
	invs, err := s.queryInvitations(ctx, `i.org_id = $1`, p.OrgID)
	if err != nil {
		return nil, err
	}
	s.withURL(invs...)
	return connect.NewResponse(&accountv1.ListInvitationsResponse{Invitations: invs}), nil
}

func (s *Service) RevokeInvitation(ctx context.Context, req *connect.Request[accountv1.RevokeInvitationRequest]) (*connect.Response[accountv1.RevokeInvitationResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	if s.hooks.Invitations != nil {
		if err := s.hooks.Invitations.Revoke(ctx, p, req.Msg.GetId()); err != nil {
			return nil, err
		}
		s.store.Record(ctx, "invitation.revoke", "invitation", req.Msg.GetId(), nil)
		return connect.NewResponse(&accountv1.RevokeInvitationResponse{}), nil
	}
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("id must be a UUID"))
	}
	tag, err := s.store.pg.Exec(ctx, `UPDATE org_invitations SET revoked_at = now()
		WHERE id = $1 AND org_id = $2 AND accepted_at IS NULL AND revoked_at IS NULL`, id, p.OrgID)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("invitation not found"))
	}
	s.store.Record(ctx, "invitation.revoke", "invitation", id.String(), nil)
	return connect.NewResponse(&accountv1.RevokeInvitationResponse{}), nil
}

func (s *Service) AcceptInvitation(ctx context.Context, req *connect.Request[accountv1.AcceptInvitationRequest]) (*connect.Response[accountv1.AcceptInvitationResponse], error) {
	p, err := RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("id must be a UUID"))
	}
	email := strings.ToLower(strings.TrimSpace(p.Email))
	notFound := connect.NewError(connect.CodeNotFound, errors.New("invitation not found or no longer valid"))
	if p.UserID == uuid.Nil || email == "" {
		return nil, notFound
	}
	var orgID uuid.UUID
	var role string
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		// Addressed to the caller's verified e-mail, open and unexpired; locked so it is used once.
		// The inviter must still be an owner (an operator's invitation has no inviter row):
		// invitations sent by someone who was removed or demoted since stop working.
		err := tx.QueryRow(ctx, `SELECT i.org_id, i.role FROM org_invitations i JOIN organizations o ON o.id = i.org_id
			WHERE i.id = $1 AND i.email = $2 AND i.accepted_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > $3
			AND o.disabled_at IS NULL
			AND (i.invited_by IS NULL OR EXISTS (SELECT 1 FROM memberships m WHERE m.org_id = i.org_id AND m.user_id = i.invited_by AND m.role = 'owner'))
			FOR UPDATE OF i`, id, email, s.now()).Scan(&orgID, &role)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE org_invitations SET accepted_at = now(), accepted_by = $2 WHERE id = $1`, id, p.UserID); err != nil {
			return err
		}
		// Never lowers the role of someone who is already a member.
		_, err = tx.Exec(ctx, `INSERT INTO memberships (org_id, user_id, role) VALUES ($1, $2, $3)
			ON CONFLICT (org_id, user_id) DO UPDATE SET role = CASE WHEN memberships.role = 'owner' THEN 'owner' ELSE EXCLUDED.role END`,
			orgID, p.UserID, role)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := s.store.Audit(ctx, AuditEntry{OrgID: orgID, UserID: p.UserID, Actor: p.Actor(), Action: "invitation.accept",
		TargetType: "invitation", TargetID: id.String(), IP: p.IP, UserAgent: p.UserAgent, Details: map[string]string{"role": role}}); err != nil {
		s.store.log.Error("audit", "err", err, "action", "invitation.accept")
	}
	org, err := s.store.Org(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&accountv1.AcceptInvitationResponse{Organization: orgProto(org), Role: roleProto(Role(role))}), nil
}

// hookInvitation converts a distribution's invitation for an owner of its organization.
func (s *Service) hookInvitation(ctx context.Context, p *Principal, inv Invitation) *accountv1.Invitation {
	out := &accountv1.Invitation{Id: inv.ID, Email: inv.Email, Role: roleProto(inv.Role), Inviter: inv.Inviter, Url: inv.URL,
		CreateTime: timestamppb.New(inv.Created), ExpireTime: timestamppb.New(inv.Expires)}
	if !inv.Emailed.IsZero() {
		out.EmailTime = timestamppb.New(inv.Emailed)
	}
	if org, err := s.store.Org(ctx, p.OrgID); err == nil {
		out.Organization = orgProto(org)
	}
	return out
}

var errNoJoinLinks = connect.NewError(connect.CodeUnimplemented, errors.New("this deployment has no join links"))

func joinLinkProto(l *JoinLink) *accountv1.JoinLink {
	if l == nil {
		return nil
	}
	return &accountv1.JoinLink{Url: l.URL, Domains: l.Domains, Creator: l.Creator, CreateTime: timestamppb.New(l.Created)}
}

func (s *Service) joinLinks() (JoinLinks, bool) {
	j, ok := s.hooks.Invitations.(JoinLinks)
	return j, ok && s.hooks.Invitations != nil
}

func (s *Service) GetJoinLink(ctx context.Context, _ *connect.Request[accountv1.GetJoinLinkRequest]) (*connect.Response[accountv1.GetJoinLinkResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	j, ok := s.joinLinks()
	if !ok {
		return nil, errNoJoinLinks
	}
	l, domain, why, err := j.GetJoinLink(ctx, p)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&accountv1.GetJoinLinkResponse{JoinLink: joinLinkProto(l), Domain: domain, UnavailableReason: why}), nil
}

func (s *Service) SetJoinLink(ctx context.Context, req *connect.Request[accountv1.SetJoinLinkRequest]) (*connect.Response[accountv1.SetJoinLinkResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	j, ok := s.joinLinks()
	if !ok {
		return nil, errNoJoinLinks
	}
	var domains []string
	for _, d := range req.Msg.GetDomains() {
		d = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(d)), "@")
		if d != "" {
			domains = append(domains, d)
		}
	}
	l, err := j.SetJoinLink(ctx, p, JoinLinkUpdate{Enabled: req.Msg.GetEnabled(), Domains: domains, KeepAddress: req.Msg.GetKeepAddress()})
	if err != nil {
		return nil, err
	}
	action := "join_link.off"
	if req.Msg.GetEnabled() {
		action = "join_link.set"
	}
	s.store.Record(ctx, action, "organization", p.OrgID.String(), map[string]string{"domains": strings.Join(domains, ",")})
	return connect.NewResponse(&accountv1.SetJoinLinkResponse{JoinLink: joinLinkProto(l)}), nil
}
