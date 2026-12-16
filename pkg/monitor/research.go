package monitor

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
	"github.com/nomukaiki/sancho-observer/pkg/research"
)

// ResearchService implements research sharing settings and the survey library (ADR 0023
// section 9). Settings are scoped by the caller's organization; the library holds no tenant
// data (approved questions were reviewed by the operator).
type ResearchService struct {
	pg    *pgxpool.Pool
	store *research.Store
}

var _ monitorv1connect.ResearchServiceHandler = (*ResearchService)(nil)

func NewResearchService(pg *pgxpool.Pool, store *research.Store) *ResearchService {
	return &ResearchService{pg: pg, store: store}
}

func (s *ResearchService) GetResearchSettings(ctx context.Context, _ *connect.Request[monitorv1.GetResearchSettingsRequest]) (*connect.Response[monitorv1.GetResearchSettingsResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.store.Sharing(ctx, s.pg, p.OrgID)
	if err != nil {
		return nil, err
	}
	res := &monitorv1.GetResearchSettingsResponse{Sharing: st.Sharing, IsDefault: st.IsDefault, UpdatedBy: st.UpdatedBy}
	if !st.UpdatedAt.IsZero() {
		res.UpdatedTime = timestamppb.New(st.UpdatedAt)
	}
	return connect.NewResponse(res), nil
}

func (s *ResearchService) UpdateResearchSettings(ctx context.Context, req *connect.Request[monitorv1.UpdateResearchSettingsRequest]) (*connect.Response[monitorv1.UpdateResearchSettingsResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := oauth.GrantFrom(ctx); ok {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only a person in the Sancho web app can change research sharing"))
	}
	if !p.IsOwner() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only organization owners can change research sharing"))
	}
	if err := s.store.SetSharing(ctx, p.OrgID, req.Msg.GetSharing(), p.Actor()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateResearchSettingsResponse{Sharing: req.Msg.GetSharing()}), nil
}

func (s *ResearchService) ListSurveyLibrary(ctx context.Context, req *connect.Request[monitorv1.ListSurveyLibraryRequest]) (*connect.Response[monitorv1.ListSurveyLibraryResponse], error) {
	if _, err := account.Require(ctx); err != nil {
		return nil, err
	}
	list, err := s.store.Library(ctx, req.Msg.GetQuery(), int(req.Msg.GetLimit()))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.ListSurveyLibraryResponse{Questions: list}), nil
}
