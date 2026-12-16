package monitor

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/companion"
)

// CompanionPolicy lets a distribution check companion configurations before they are saved
// (for example to limit campaigns by plan). It runs inside the update transaction after the
// configuration passed the engine's own validation. Return a connect error to refuse.
type CompanionPolicy interface {
	CheckCompanionConfig(ctx context.Context, tx pgx.Tx, orgID, serverID uuid.UUID, cfg *companionv1.CompanionConfig) error
}

// Resource attributes SDKs set to report the companion configuration they applied (ADR 0016).
const (
	AttrCompanionRevision = "sancho.companion.revision"
	AttrCompanionCeiling  = "sancho.companion.ceiling"
)

// CompanionService stores the per-server companion configuration (ADR 0016). Every request
// carries server_id, which TenantInterceptor checks against the caller's organization.
type CompanionService struct {
	pg     *pgxpool.Pool
	ch     driver.Conn
	policy CompanionPolicy
	now    func() time.Time
}

var _ monitorv1connect.CompanionServiceHandler = (*CompanionService)(nil)

func NewCompanionService(pg *pgxpool.Pool, ch driver.Conn, policy CompanionPolicy) *CompanionService {
	return &CompanionService{pg: pg, ch: ch, policy: policy, now: time.Now}
}

func (s *CompanionService) GetCompanionConfig(ctx context.Context, req *connect.Request[monitorv1.GetCompanionConfigRequest]) (*connect.Response[monitorv1.GetCompanionConfigResponse], error) {
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	res := &monitorv1.GetCompanionConfigResponse{Config: &companionv1.CompanionConfig{}}
	var rev int64
	var raw []byte
	var updated time.Time
	err = s.pg.QueryRow(ctx, `SELECT revision, config, updated_by, updated_at FROM companion_configs WHERE server_id = $1`, sid).
		Scan(&rev, &raw, &res.UpdatedBy, &updated)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		if res.Config, err = companion.Unmarshal(raw); err != nil {
			return nil, err
		}
		res.Revision = uint64(rev)
		res.UpdatedTime = timestamppb.New(updated)
	}
	if s.ch != nil {
		if res.Instances, err = s.instances(ctx, sid); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(res), nil
}

// instances counts the server's SDK instances of the last hour by the revision they applied.
func (s *CompanionService) instances(ctx context.Context, sid uuid.UUID) ([]*monitorv1.CompanionInstances, error) {
	rows, err := s.ch.Query(ctx, `SELECT resource_attributes[?] AS s_rev, resource_attributes[?] AS s_ceiling, uniqExact(instance_id) AS s_n
		FROM events WHERE server_id = toUUID(?) AND timestamp >= fromUnixTimestamp64Milli(?, 'UTC') AND instance_id != ''
		GROUP BY s_rev, s_ceiling ORDER BY s_n DESC LIMIT 20`,
		AttrCompanionRevision, AttrCompanionCeiling, sid.String(), s.now().Add(-time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byRev := map[int64]*monitorv1.CompanionInstances{}
	var out []*monitorv1.CompanionInstances
	for rows.Next() {
		var revS, ceiling string
		var n uint64
		if err := rows.Scan(&revS, &ceiling, &n); err != nil {
			return nil, err
		}
		// Revisions are Postgres bigints: parse as int64 so the map key cannot overflow.
		key, err := strconv.ParseInt(revS, 10, 64)
		supported := err == nil && key >= 0
		if !supported {
			key = -1
		}
		in := byRev[key]
		if in == nil {
			in = &monitorv1.CompanionInstances{Supported: supported}
			if supported {
				in.Revision = uint64(key)
			}
			byRev[key] = in
			out = append(out, in)
		}
		in.Instances += n
		for _, c := range strings.Split(ceiling, ",") {
			if c = strings.TrimSpace(c); c != "" && !slices.Contains(in.Ceiling, c) {
				in.Ceiling = append(in.Ceiling, c)
			}
		}
	}
	return out, rows.Err()
}

func (s *CompanionService) UpdateCompanionConfig(ctx context.Context, req *connect.Request[monitorv1.UpdateCompanionConfigRequest]) (*connect.Response[monitorv1.UpdateCompanionConfigResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	cfg := req.Msg.GetConfig()
	if cfg == nil {
		cfg = &companionv1.CompanionConfig{}
	}
	if err := companion.Validate(cfg); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	raw, err := companion.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	by := p.Email
	if by == "" {
		by = "operator"
	}
	var rev int64
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		cur, _, err := lockCompanionConfig(ctx, tx, sid)
		if err != nil {
			return err
		}
		if cur != req.Msg.GetRevision() {
			return connect.NewError(connect.CodeAborted, errors.New("the configuration was changed by someone else; reload and try again"))
		}
		if s.policy != nil {
			if err := s.policy.CheckCompanionConfig(ctx, tx, p.OrgID, sid, cfg); err != nil {
				return err
			}
		}
		rev, err = saveCompanionConfig(ctx, tx, sid, raw, by)
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateCompanionConfigResponse{Config: cfg, Revision: uint64(rev)}), nil
}

// lockCompanionConfig reads a server's stored configuration for update (revision 0 and an
// empty configuration when none is stored).
func lockCompanionConfig(ctx context.Context, tx pgx.Tx, sid uuid.UUID) (uint64, *companionv1.CompanionConfig, error) {
	var cur int64
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT revision, config FROM companion_configs WHERE server_id = $1 FOR UPDATE`, sid).Scan(&cur, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, &companionv1.CompanionConfig{}, nil
	}
	if err != nil {
		return 0, nil, err
	}
	cfg, err := companion.Unmarshal(raw)
	return uint64(cur), cfg, err
}

// saveCompanionConfig stores a configuration (already validated) as the next revision.
func saveCompanionConfig(ctx context.Context, tx pgx.Tx, sid uuid.UUID, raw []byte, by string) (int64, error) {
	var rev int64
	err := tx.QueryRow(ctx, `INSERT INTO companion_configs (server_id, revision, config, updated_by, updated_at)
		VALUES ($1, 1, $2, $3, now())
		ON CONFLICT (server_id) DO UPDATE SET revision = companion_configs.revision + 1, config = EXCLUDED.config,
			updated_by = EXCLUDED.updated_by, updated_at = now()
		RETURNING revision`, sid, raw, by).Scan(&rev)
	return rev, err
}
