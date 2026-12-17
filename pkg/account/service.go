package account

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1/accountv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/email"
)

// Service implements sancho.account.v1.AccountService.
type Service struct {
	store  *Store
	limits Limits // nil: no quotas
	// allowCreate enables CreateOrganization (off: a single organization per deployment).
	allowCreate bool
	// invitationURL, if set, gives owners a link to share for each invitation.
	invitationURL func(id uuid.UUID) string
	// mailer, if set, e-mails each new invitation's link (WithInvitationEmail).
	mailer email.Sender
	// hooks are a distribution's team hooks (WithHooks).
	hooks Hooks
	now   func() time.Time
}

var _ accountv1connect.AccountServiceHandler = (*Service)(nil)

func NewService(store *Store) *Service { return &Service{store: store, now: time.Now} }

// WithOrganizationCreation lets signed-in users create organizations (off by default: a
// self-hosted deployment keeps its single default organization) and returns s.
func (s *Service) WithOrganizationCreation(allow bool) *Service {
	s.allowCreate = allow
	return s
}

// WithInvitationURL sets the link an invitee opens to accept invitation id (nil: none), shown
// to the organization's owners as Invitation.url so they can share it directly, and returns
// s. The link must not grant anything by itself: accepting still requires signing in with the
// invited address.
func (s *Service) WithInvitationURL(f func(id uuid.UUID) string) *Service {
	s.invitationURL = f
	return s
}

// WithLimits sets the quotas on organizations and members (nil: none) and returns s.
func (s *Service) WithLimits(l Limits) *Service {
	s.limits = l
	return s
}

func orgProto(o *Org) *accountv1.Organization {
	return &accountv1.Organization{Id: o.ID.String(), Name: o.Name, CreateTime: timestamppb.New(o.Created)}
}

func roleProto(r Role) accountv1.Role {
	switch r {
	case RoleOwner:
		return accountv1.Role_ROLE_OWNER
	case RoleMember:
		return accountv1.Role_ROLE_MEMBER
	}
	return accountv1.Role_ROLE_UNSPECIFIED
}

func u32(v int) uint32 {
	if v < 0 {
		return 0
	}
	return uint32(v)
}

func (s *Service) GetCurrentUser(ctx context.Context, _ *connect.Request[accountv1.GetCurrentUserRequest]) (*connect.Response[accountv1.GetCurrentUserResponse], error) {
	p, err := RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	res := &accountv1.GetCurrentUserResponse{Operator: p.Operator, CanCreateOrganization: s.allowCreate && !p.Operator && p.UserID != uuid.Nil, SignInProvider: p.Provider}
	if p.Operator && p.Provider == "" {
		res.SignInProvider = "admin_token"
	}
	if p.OrgID != uuid.Nil {
		org, err := s.store.Org(ctx, p.OrgID)
		if err != nil {
			return nil, err
		}
		servers, tokens, err := s.store.Usage(ctx, p.OrgID)
		if err != nil {
			return nil, err
		}
		members, err := s.store.MemberCount(ctx, p.OrgID)
		if err != nil {
			return nil, err
		}
		res.Organization = orgProto(org)
		res.Role = roleProto(p.Role)
		res.Usage = &accountv1.Usage{Servers: u32(servers), ActiveTokens: u32(tokens), Members: u32(members)}
		s.teamFields(ctx, p, res)
	}
	res.OrganizationPinned = OrgPinned(ctx)
	if p.Operator {
		res.Memberships = []*accountv1.Membership{{Organization: res.Organization, Role: accountv1.Role_ROLE_OWNER}}
		return connect.NewResponse(res), nil
	}
	if s.hooks.AccountMenu != nil {
		m, err := s.hooks.AccountMenu(ctx, p)
		if err != nil {
			return nil, err
		}
		res.AccountMenu = menuProto(m)
	}
	u := &accountv1.User{Id: p.UserID.String()}
	var created time.Time
	if err := s.store.pg.QueryRow(ctx, `SELECT email, name, picture_url, created_at FROM users WHERE id = $1`, p.UserID).
		Scan(&u.Email, &u.Name, &u.PictureUrl, &created); err != nil {
		return nil, err
	}
	u.CreateTime = timestamppb.New(created)
	res.User = u
	if res.Invitations, err = s.invitationsFor(ctx, p.Email); err != nil {
		return nil, err
	}
	rows, err := s.store.pg.Query(ctx, `SELECT o.id, o.name, o.created_at, m.role FROM memberships m
		JOIN organizations o ON o.id = m.org_id WHERE m.user_id = $1 AND o.disabled_at IS NULL ORDER BY o.name, o.created_at`, p.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var o Org
		var role string
		if err := rows.Scan(&o.ID, &o.Name, &o.Created, &role); err != nil {
			return nil, err
		}
		res.Memberships = append(res.Memberships, &accountv1.Membership{Organization: orgProto(&o), Role: roleProto(Role(role))})
	}
	return connect.NewResponse(res), rows.Err()
}

func (s *Service) UpdateOrganization(ctx context.Context, req *connect.Request[accountv1.UpdateOrganizationRequest]) (*connect.Response[accountv1.UpdateOrganizationResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	if s.hooks.TeamSettingsURL != nil && s.hooks.TeamSettingsURL(ctx, p.OrgID) != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this team is renamed where it is managed: use Manage team"))
	}
	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" || len(name) > 100 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required (max 100 characters)"))
	}
	if _, err := s.store.pg.Exec(ctx, `UPDATE organizations SET name = $2, updated_at = now() WHERE id = $1`, p.OrgID, name); err != nil {
		return nil, err
	}
	s.store.Record(ctx, "org.update", "organization", p.OrgID.String(), map[string]string{"name": name})
	org, err := s.store.Org(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&accountv1.UpdateOrganizationResponse{Organization: orgProto(org)}), nil
}

func (s *Service) ListMembers(ctx context.Context, _ *connect.Request[accountv1.ListMembersRequest]) (*connect.Response[accountv1.ListMembersResponse], error) {
	p, err := Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.pg.Query(ctx, `SELECT `+memberColumns+`
		FROM memberships m JOIN users u ON u.id = m.user_id WHERE m.org_id = $1 ORDER BY m.created_at`, p.OrgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &accountv1.ListMembersResponse{}
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		res.Members = append(res.Members, m)
	}
	return connect.NewResponse(res), rows.Err()
}

func (s *Service) ListAuditEvents(ctx context.Context, req *connect.Request[accountv1.ListAuditEventsRequest]) (*connect.Response[accountv1.ListAuditEventsResponse], error) {
	p, err := RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	size := int(req.Msg.GetPageSize())
	if size <= 0 {
		size = 50
	}
	if size > 200 {
		size = 200
	}
	before := int64(1<<63 - 1)
	if t := req.Msg.GetPageToken(); t != "" {
		before, err = strconv.ParseInt(t, 10, 64)
		if err != nil || before <= 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
	}
	rows, err := s.store.pg.Query(ctx, `SELECT id, time, actor, action, target_type, target_id, ip, details
		FROM audit_log WHERE org_id = $1 AND id < $2 ORDER BY id DESC LIMIT $3`, p.OrgID, before, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &accountv1.ListAuditEventsResponse{}
	var lastID int64
	for rows.Next() {
		var id int64
		var t time.Time
		var details []byte
		e := &accountv1.AuditEvent{}
		if err := rows.Scan(&id, &t, &e.Actor, &e.Action, &e.TargetType, &e.TargetId, &e.Ip, &details); err != nil {
			return nil, err
		}
		if len(res.Events) == size {
			res.NextPageToken = strconv.FormatInt(lastID, 10)
			break
		}
		e.Id, e.Time = strconv.FormatInt(id, 10), timestamppb.New(t)
		_ = json.Unmarshal(details, &e.Details)
		res.Events = append(res.Events, e)
		lastID = id
	}
	return connect.NewResponse(res), rows.Err()
}

// teamFields fills in what the distribution's team hooks say about the active organization.
func (s *Service) teamFields(ctx context.Context, p *Principal, res *accountv1.GetCurrentUserResponse) {
	h := s.hooks
	if h.TeamAddress != nil {
		res.TeamAddress = h.TeamAddress(ctx, p.OrgID)
	}
	if h.TeamSettingsURL != nil {
		res.TeamSettingsUrl = h.TeamSettingsURL(ctx, p.OrgID)
	}
	if h.TeamIconURL != nil {
		res.TeamIconUrl = h.TeamIconURL(ctx, p.OrgID)
	}
	if h.Invitations != nil {
		res.TeamInvitations = true
		_, res.JoinLinks = h.Invitations.(JoinLinks)
	}
	if h.StorageQuota != nil {
		q, err := h.StorageQuota(ctx, p.OrgID)
		if err != nil {
			s.store.log.Warn("storage quota", "err", err, "org_id", p.OrgID)
		} else if q != nil {
			res.StorageQuota = &accountv1.StorageQuota{LimitBytes: q.LimitBytes, UsedBytes: q.UsedBytes, Label: q.Label, Detail: q.Detail,
				Url: q.URL, UrlLabel: q.URLLabel, Notice: q.Notice}
		}
	}
}

func menuProto(m *Menu) *accountv1.AccountMenu {
	if m == nil {
		return nil
	}
	out := &accountv1.AccountMenu{}
	for _, t := range m.Teams {
		out.Teams = append(out.Teams, &accountv1.MenuTeam{Name: t.Name, Url: t.URL, Role: roleProto(t.Role), Current: t.Current, IconUrl: t.IconURL})
	}
	for _, l := range m.Links {
		out.Links = append(out.Links, &accountv1.MenuLink{Label: l.Label, Url: l.URL})
	}
	if m.TopLink != nil {
		out.TopLink = &accountv1.MenuLink{Label: m.TopLink.Label, Url: m.TopLink.URL}
	}
	return out
}
