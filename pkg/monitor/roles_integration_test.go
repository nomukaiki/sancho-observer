package monitor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// join invites email to u's organization with role and has a new user with that address
// accept it; it returns the new member acting in the organization.
func (e *env) join(u *user, email string, role accountv1.Role) *user {
	e.t.Helper()
	ctx := context.Background()
	inv, err := u.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: email, Role: role}))
	if err != nil {
		e.t.Fatal(err)
	}
	v := e.signedIn(email)
	if _, err := v.acct.AcceptInvitation(ctx, connect.NewRequest(&accountv1.AcceptInvitationRequest{Id: inv.Msg.GetInvitation().GetId()})); err != nil {
		e.t.Fatal(err)
	}
	return e.as(v, u.orgID)
}

func (e *env) roleOf(u *user) accountv1.Role {
	e.t.Helper()
	me, err := u.acct.GetCurrentUser(context.Background(), connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil {
		e.t.Fatal(err)
	}
	return me.Msg.GetRole()
}

// TestRoles: admins (owners) manage people and settings, members use the product and can
// leave, and a team always keeps an admin (ADR 0024).
func TestRoles(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ann := e.newUser("ann@example.com")
	bob := e.join(ann, "bob@example.com", accountv1.Role_ROLE_UNSPECIFIED) // unspecified = member
	if got := e.roleOf(bob); got != accountv1.Role_ROLE_MEMBER {
		t.Fatalf("invited without a role: %v, want member", got)
	}

	// Members use the product but cannot manage people or team settings.
	if _, err := bob.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "Bob's"})); err != nil {
		t.Fatalf("member creates a server: %v", err)
	}
	if _, err := bob.acct.ListMembers(ctx, connect.NewRequest(&accountv1.ListMembersRequest{})); err != nil {
		t.Fatalf("member lists people: %v", err)
	}
	denied := map[string]error{}
	_, denied["SetMemberRole"] = bob.acct.SetMemberRole(ctx, connect.NewRequest(&accountv1.SetMemberRoleRequest{UserId: bob.userID.String(), Role: accountv1.Role_ROLE_OWNER}))
	_, denied["RemoveMember"] = bob.acct.RemoveMember(ctx, connect.NewRequest(&accountv1.RemoveMemberRequest{UserId: ann.userID.String()}))
	_, denied["CreateInvitation"] = bob.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "x@example.com"}))
	_, denied["UpdateOrganization"] = bob.acct.UpdateOrganization(ctx, connect.NewRequest(&accountv1.UpdateOrganizationRequest{Name: "Bob's team"}))
	_, denied["UpdateStorageSettings"] = bob.sets.UpdateStorageSettings(ctx, connect.NewRequest(&monitorv1.UpdateStorageSettingsRequest{
		Settings: &monitorv1.StorageSettings{EventRetentionDays: 7, RollupRetentionDays: 30}}))
	_, denied["UpdateBigQueryExport"] = bob.sets.UpdateBigQueryExport(ctx, connect.NewRequest(&monitorv1.UpdateBigQueryExportRequest{}))
	_, denied["GetJoinLink"] = bob.acct.GetJoinLink(ctx, connect.NewRequest(&accountv1.GetJoinLinkRequest{}))
	for rpc, err := range denied {
		if codeOf(err) != connect.CodePermissionDenied {
			t.Errorf("member %s: %v, want permission_denied", rpc, err)
		}
	}

	// The last admin can be neither demoted nor removed, and cannot leave.
	if _, err := ann.acct.SetMemberRole(ctx, connect.NewRequest(&accountv1.SetMemberRoleRequest{UserId: ann.userID.String(), Role: accountv1.Role_ROLE_MEMBER})); codeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("demote the last admin: %v", err)
	}
	if _, err := ann.acct.LeaveOrganization(ctx, connect.NewRequest(&accountv1.LeaveOrganizationRequest{})); codeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("last admin leaves: %v", err)
	}
	if _, err := ann.acct.SetMemberRole(ctx, connect.NewRequest(&accountv1.SetMemberRoleRequest{UserId: bob.userID.String()})); codeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("role unspecified: %v", err)
	}
	if _, err := ann.acct.SetMemberRole(ctx, connect.NewRequest(&accountv1.SetMemberRoleRequest{UserId: uuid.NewString(), Role: accountv1.Role_ROLE_OWNER})); codeOf(err) != connect.CodeNotFound {
		t.Fatalf("promote a stranger: %v", err)
	}

	// Promote Bob; now Ann may step down and leave, and Bob is the last admin.
	res, err := ann.acct.SetMemberRole(ctx, connect.NewRequest(&accountv1.SetMemberRoleRequest{UserId: bob.userID.String(), Role: accountv1.Role_ROLE_OWNER}))
	if err != nil || res.Msg.GetMember().GetRole() != accountv1.Role_ROLE_OWNER || res.Msg.GetMember().GetUser().GetEmail() != "bob@example.com" {
		t.Fatalf("promote: %v %v", res, err)
	}
	if _, err := ann.acct.SetMemberRole(ctx, connect.NewRequest(&accountv1.SetMemberRoleRequest{UserId: ann.userID.String(), Role: accountv1.Role_ROLE_MEMBER})); err != nil {
		t.Fatalf("demote self with another admin: %v", err)
	}
	if got := e.roleOf(ann); got != accountv1.Role_ROLE_MEMBER {
		t.Fatalf("ann after stepping down: %v", got)
	}
	if _, err := ann.acct.LeaveOrganization(ctx, connect.NewRequest(&accountv1.LeaveOrganizationRequest{})); err != nil {
		t.Fatalf("member leaves: %v", err)
	}
	if _, err := ann.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{})); err == nil {
		t.Fatal("ann still has access after leaving")
	}
	if want := bob.orgID.String() + "/" + ann.userID.String(); len(e.removed) != 1 || e.removed[0] != want {
		t.Fatalf("MemberRemoved calls %v, want [%s]", e.removed, want)
	}
	// The team's server stays.
	list, err := bob.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
	if err != nil || len(list.Msg.GetServers()) != 1 {
		t.Fatalf("servers after ann left: %v %v", list, err)
	}
}

// TestRemovalRevokesAccess: removing someone ends their OAuth grants and invitations in the
// team at once, in the same transaction; invitations of a demoted admin stop working.
func TestRemovalRevokesAccess(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ann := e.newUser("ann@example.com")
	carl := e.join(ann, "carl@example.com", accountv1.Role_ROLE_OWNER)
	other := e.newUser("zed@example.com") // carl's grants elsewhere are not touched

	// Carl holds an MCP/CLI grant in the team and in another one, and sent an invitation.
	grant := func(org uuid.UUID) []byte {
		hash := []byte(uuid.NewString())
		if _, err := e.pg.Exec(ctx, `INSERT INTO oauth_tokens (token_hash, kind, family_id, client_id, scope, resource, org_id, identity, expires_at)
			VALUES ($1, 'refresh', $2, 'sancho-cli', 'analytics:read', 'https://app.test/api', $3, $4, now() + interval '1 day')`,
			hash, uuid.New(), org, `{"sub":"`+carl.userID.String()+`","name":"carl@example.com"}`); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	inTeam, elsewhere := grant(ann.orgID), grant(other.orgID)
	if _, err := carl.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "dan@example.com"})); err != nil {
		t.Fatal(err)
	}
	if _, err := ann.acct.RemoveMember(ctx, connect.NewRequest(&accountv1.RemoveMemberRequest{UserId: carl.userID.String()})); err != nil {
		t.Fatal(err)
	}
	revoked := func(hash []byte) bool {
		var at *time.Time
		if err := e.pg.QueryRow(ctx, `SELECT revoked_at FROM oauth_tokens WHERE token_hash = $1`, hash).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at != nil
	}
	if !revoked(inTeam) || revoked(elsewhere) {
		t.Fatalf("grants revoked: in team %v (want true), elsewhere %v (want false)", revoked(inTeam), revoked(elsewhere))
	}
	if _, err := carl.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{})); err == nil {
		t.Fatal("carl still has access after removal")
	}
	dan := e.signedIn("dan@example.com")
	me, err := dan.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil || len(me.Msg.GetInvitations()) != 0 {
		t.Fatalf("invitation of a removed admin still open: %v %v", me, err)
	}

	// A demoted admin's open invitations stop working, checked when they are accepted.
	bob := e.join(ann, "bob@example.com", accountv1.Role_ROLE_OWNER)
	inv, err := bob.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "eve@example.com"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ann.acct.SetMemberRole(ctx, connect.NewRequest(&accountv1.SetMemberRoleRequest{UserId: bob.userID.String(), Role: accountv1.Role_ROLE_MEMBER})); err != nil {
		t.Fatal(err)
	}
	eve := e.signedIn("eve@example.com")
	if _, err := eve.acct.AcceptInvitation(ctx, connect.NewRequest(&accountv1.AcceptInvitationRequest{Id: inv.Msg.GetInvitation().GetId()})); codeOf(err) != connect.CodeNotFound {
		t.Fatalf("accepting a demoted admin's invitation: %v", err)
	}
}

// fakeInvitations is a distribution's invitations with a join link.
type fakeInvitations struct {
	invs []account.Invitation
	link *account.JoinLink
}

func (f *fakeInvitations) List(context.Context, uuid.UUID) ([]account.Invitation, error) {
	return f.invs, nil
}
func (f *fakeInvitations) Create(_ context.Context, p *account.Principal, email string, role account.Role) (account.Invitation, error) {
	inv := account.Invitation{ID: "inv-1", Email: email, Role: role, Inviter: p.Email, Created: time.Now(), Expires: time.Now().Add(7 * 24 * time.Hour),
		URL: "https://acme.example/join/abc"}
	f.invs = append(f.invs, inv)
	return inv, nil
}
func (f *fakeInvitations) Revoke(_ context.Context, _ *account.Principal, id string) error {
	if len(f.invs) == 0 || f.invs[0].ID != id {
		return connect.NewError(connect.CodeNotFound, errors.New("invitation not found"))
	}
	f.invs = nil
	return nil
}
func (f *fakeInvitations) GetJoinLink(context.Context, *account.Principal) (*account.JoinLink, string, string, error) {
	return f.link, "example.com", "", nil
}
func (f *fakeInvitations) SetJoinLink(_ context.Context, p *account.Principal, u account.JoinLinkUpdate) (*account.JoinLink, error) {
	if !u.Enabled {
		f.link = nil
		return nil, nil
	}
	f.link = &account.JoinLink{URL: "https://acme.example/join/j1", Domains: u.Domains, Creator: p.Email, Created: time.Now()}
	return f.link, nil
}

// TestTeamHooks: a distribution that hosts many teams sets their address, logo, menu and
// invitations; Settings > Team becomes read-only (ADR 0025).
func TestTeamHooks(t *testing.T) {
	invs := &fakeInvitations{}
	e := newEnvWith(t, func(o *Options) {
		o.TeamAddress = func(_ context.Context, org uuid.UUID) string { return "https://acme.example" }
		o.TeamSettingsURL = func(_ context.Context, org uuid.UUID) string { return "https://account.example/teams/acme/manage" }
		o.TeamIconURL = func(context.Context, uuid.UUID) string { return "/team-icon?v=2" }
		o.AccountMenu = func(_ context.Context, p *account.Principal) (*account.Menu, error) {
			return &account.Menu{Teams: []account.MenuTeam{{Name: "Acme", URL: "https://acme.example", Role: p.Role, Current: true}},
				Links: []account.MenuLink{{Label: "Create a team", URL: "https://account.example/teams"}}}, nil
		}
		o.Invitations = invs
	})
	ctx := context.Background()
	ann := e.newUser("ann@example.com")
	me, err := ann.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	m := me.Msg
	if m.GetTeamAddress() != "https://acme.example" || !strings.HasSuffix(m.GetTeamSettingsUrl(), "/manage") || m.GetTeamIconUrl() != "/team-icon?v=2" ||
		!m.GetTeamInvitations() || !m.GetJoinLinks() || len(m.GetAccountMenu().GetTeams()) != 1 || m.GetAccountMenu().GetLinks()[0].GetLabel() != "Create a team" ||
		m.GetUsage().GetMembers() != 1 || m.GetOrganizationPinned() {
		t.Fatalf("GetCurrentUser with team hooks: %v", m)
	}
	if _, err := ann.acct.UpdateOrganization(ctx, connect.NewRequest(&accountv1.UpdateOrganizationRequest{Name: "New"})); codeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("rename where the team is managed elsewhere: %v", err)
	}
	inv, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "Bob@Example.com", Role: accountv1.Role_ROLE_OWNER}))
	if err != nil || inv.Msg.GetInvitation().GetUrl() != "https://acme.example/join/abc" || inv.Msg.GetInvitation().GetEmail() != "bob@example.com" ||
		inv.Msg.GetInvitation().GetRole() != accountv1.Role_ROLE_OWNER {
		t.Fatalf("CreateInvitation through the hook: %v %v", inv, err)
	}
	list, err := ann.acct.ListInvitations(ctx, connect.NewRequest(&accountv1.ListInvitationsRequest{}))
	if err != nil || len(list.Msg.GetInvitations()) != 1 {
		t.Fatalf("ListInvitations through the hook: %v %v", list, err)
	}
	var engineRows int
	if err := e.pg.QueryRow(ctx, `SELECT count(*) FROM org_invitations`).Scan(&engineRows); err != nil || engineRows != 0 {
		t.Fatalf("engine invitations written: %d %v", engineRows, err)
	}
	if _, err := ann.acct.RevokeInvitation(ctx, connect.NewRequest(&accountv1.RevokeInvitationRequest{Id: "inv-1"})); err != nil {
		t.Fatal(err)
	}
	set, err := ann.acct.SetJoinLink(ctx, connect.NewRequest(&accountv1.SetJoinLinkRequest{Enabled: true, Domains: []string{" @Example.COM "}}))
	if err != nil || set.Msg.GetJoinLink().GetDomains()[0] != "example.com" {
		t.Fatalf("SetJoinLink: %v %v", set, err)
	}
	got, err := ann.acct.GetJoinLink(ctx, connect.NewRequest(&accountv1.GetJoinLinkRequest{}))
	if err != nil || got.Msg.GetJoinLink().GetUrl() == "" || got.Msg.GetDomain() != "example.com" {
		t.Fatalf("GetJoinLink: %v %v", got, err)
	}

	// Without the hook, join links are not available.
	plain := newEnv(t).newUser("ann@example.com")
	if _, err := plain.acct.GetJoinLink(ctx, connect.NewRequest(&accountv1.GetJoinLinkRequest{})); codeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("GetJoinLink without a hook: %v", err)
	}
}

// TestDeleteOrganization: a distribution deletes a team with the engine's store helpers;
// users stay, other teams are untouched.
func TestDeleteOrganization(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ann := e.newUser("ann@example.com")
	e.join(ann, "bob@example.com", accountv1.Role_ROLE_MEMBER)
	srv, err := ann.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "Docs"}))
	if err != nil {
		t.Fatal(err)
	}
	keep := e.newUser("zed@example.com")
	if _, err := keep.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "Kept"})); err != nil {
		t.Fatal(err)
	}
	c, err := e.store.Contents(ctx, ann.orgID)
	if err != nil || c.Servers != 1 || c.IngestTokens != 1 || c.Members != 2 || c.ServerIDs[0].String() != srv.Msg.GetServer().GetId() {
		t.Fatalf("Contents: %+v %v", c, err)
	}
	tx, err := e.pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := e.store.DeleteOrganization(ctx, tx, ann.orgID)
	if err != nil || len(ids) != 1 {
		t.Fatalf("DeleteOrganization: %v %v", ids, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var servers, users int
	if err := e.pg.QueryRow(ctx, `SELECT (SELECT count(*) FROM mcp_servers), (SELECT count(*) FROM users)`).Scan(&servers, &users); err != nil {
		t.Fatal(err)
	}
	if servers != 1 || users != 3 {
		t.Fatalf("after delete: %d servers (want 1, the other team's), %d users (want 3)", servers, users)
	}
	tx, _ = e.pg.Begin(ctx)
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := e.store.DeleteOrganization(ctx, tx, account.DefaultOrgID); err == nil {
		t.Fatal("the default organization was deleted")
	}
}
