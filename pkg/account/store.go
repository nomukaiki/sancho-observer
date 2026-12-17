package account

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// HardMaxRetentionDays is the storage-wide upper bound of retention (also a database CHECK
// constraint on organizations).
const HardMaxRetentionDays = 3650

// Store is the Postgres-backed store of organizations, users, memberships and the audit log.
type Store struct {
	pg  *pgxpool.Pool
	log *slog.Logger
}

// NewStore returns a store. A nil logger uses slog.Default (audit failures are logged).
func NewStore(pg *pgxpool.Pool, log *slog.Logger) *Store {
	if log == nil {
		log = slog.Default()
	}
	return &Store{pg: pg, log: log}
}

// Org is an organization row.
type Org struct {
	ID                  uuid.UUID
	Name                string
	EventRetentionDays  int
	RollupRetentionDays int
	Created             time.Time
}

// Org loads an organization.
func (s *Store) Org(ctx context.Context, id uuid.UUID) (*Org, error) {
	o := &Org{ID: id}
	err := s.pg.QueryRow(ctx, `SELECT name, event_retention_days, rollup_retention_days, created_at FROM organizations WHERE id = $1`, id).
		Scan(&o.Name, &o.EventRetentionDays, &o.RollupRetentionDays, &o.Created)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("organization not found"))
	}
	if err != nil {
		return nil, err
	}
	return o, nil
}

// OrgExists reports whether an enabled organization exists.
func (s *Store) OrgExists(ctx context.Context, id uuid.UUID) (bool, error) {
	var ok bool
	err := s.pg.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM organizations WHERE id = $1 AND disabled_at IS NULL)`, id).Scan(&ok)
	return ok, err
}

// Usage counts the organization's servers and active tokens.
func (s *Store) Usage(ctx context.Context, orgID uuid.UUID) (servers, activeTokens int, err error) {
	err = s.pg.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM mcp_servers WHERE org_id = $1),
		(SELECT count(*) FROM ingest_tokens t JOIN mcp_servers s ON s.id = t.server_id WHERE s.org_id = $1 AND COALESCE(LEAST(t.expires_at, t.revoked_at) > now(), true))`, orgID).
		Scan(&servers, &activeTokens)
	return
}

// MemberCount counts the people in an organization.
func (s *Store) MemberCount(ctx context.Context, orgID uuid.UUID) (n int, err error) {
	err = s.pg.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE org_id = $1`, orgID).Scan(&n)
	return
}

// CreateOrganization adds an organization with the default retention.
func (s *Store) CreateOrganization(ctx context.Context, name string) (uuid.UUID, error) {
	id := uuid.New()
	_, err := s.pg.Exec(ctx, `INSERT INTO organizations (id, name) VALUES ($1, $2)`, id, trunc(strings.TrimSpace(name), 100))
	return id, err
}

// CreateUser adds a user. Linking the user to an external identity (sign-in provider) is up
// to the distribution that authenticates users.
func (s *Store) CreateUser(ctx context.Context, email, name string) (uuid.UUID, error) {
	id := uuid.New()
	_, err := s.pg.Exec(ctx, `INSERT INTO users (id, email, name) VALUES ($1, $2, $3)`,
		id, strings.ToLower(strings.TrimSpace(email)), trunc(name, 200))
	return id, err
}

// AddMember adds a user to an organization, or changes the user's role if already a member.
func (s *Store) AddMember(ctx context.Context, orgID, userID uuid.UUID, role Role) error {
	if role != RoleOwner && role != RoleMember {
		return errors.New("role must be owner or member")
	}
	_, err := s.pg.Exec(ctx, `INSERT INTO memberships (org_id, user_id, role) VALUES ($1, $2, $3)
		ON CONFLICT (org_id, user_id) DO UPDATE SET role = EXCLUDED.role`, orgID, userID, string(role))
	return err
}

// MemberRole returns the user's role in an enabled organization, or "" if the user is not a
// member (or the user or organization is disabled).
func (s *Store) MemberRole(ctx context.Context, orgID, userID uuid.UUID) (Role, error) {
	var role string
	err := s.pg.QueryRow(ctx, `SELECT m.role FROM memberships m
		JOIN organizations o ON o.id = m.org_id JOIN users u ON u.id = m.user_id
		WHERE m.org_id = $1 AND m.user_id = $2 AND o.disabled_at IS NULL AND u.disabled_at IS NULL`, orgID, userID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return Role(role), err
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Cut on a rune boundary.
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// AuditEntry is one audit log record.
type AuditEntry struct {
	OrgID      uuid.UUID // uuid.Nil if not tied to an organization
	UserID     uuid.UUID // uuid.Nil for the operator / anonymous
	Actor      string
	Action     string
	TargetType string
	TargetID   string
	IP         string
	UserAgent  string
	Details    map[string]string
}

// Audit stores e.
func (s *Store) Audit(ctx context.Context, e AuditEntry) error {
	details, _ := json.Marshal(e.Details)
	if e.Details == nil {
		details = []byte("{}")
	}
	_, err := s.pg.Exec(ctx, `INSERT INTO audit_log (org_id, user_id, actor, action, target_type, target_id, ip, user_agent, details)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		nullUUID(e.OrgID), nullUUID(e.UserID), trunc(e.Actor, 320), e.Action, e.TargetType, e.TargetID, trunc(e.IP, 100), trunc(e.UserAgent, 500), details)
	return err
}

// Record audits an action by the caller in its active organization. Failures are logged,
// never returned: auditing must not break the operation it describes.
func (s *Store) Record(ctx context.Context, action, targetType, targetID string, details map[string]string) {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return
	}
	if err := s.Audit(ctx, AuditEntry{OrgID: p.OrgID, UserID: p.UserID, Actor: p.Actor(), Action: action,
		TargetType: targetType, TargetID: targetID, IP: p.IP, UserAgent: p.UserAgent, Details: details}); err != nil {
		s.log.Error("audit", "err", err, "action", action)
	}
}

func nullUUID(u uuid.UUID) *uuid.UUID {
	if u == uuid.Nil {
		return nil
	}
	return &u
}
