package account

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
)

// A deployment keeps its single organization unless the distribution enables creation.
func TestCreateOrganizationIsOffByDefault(t *testing.T) {
	ctx := WithPrincipal(context.Background(), &Principal{UserID: uuid.New(), Email: "a@example.com"})
	req := connect.NewRequest(&accountv1.CreateOrganizationRequest{Name: "Second"})
	if _, err := NewService(nil).CreateOrganization(ctx, req); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("stock service: %v", err)
	}
	op := WithPrincipal(context.Background(), &Principal{Operator: true, OrgID: DefaultOrgID})
	if _, err := NewService(nil).CreateOrganization(op, req); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator on the stock service: %v", err)
	}
}
