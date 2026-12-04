package mcptools

import (
	"testing"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

func TestUserAndAccountDimensions(t *testing.T) {
	fs, err := parseFilters(map[string][]string{"user": {"u1"}, "account": {"acme"}})
	if err != nil || len(fs) != 2 {
		t.Fatalf("filters: %v %v", fs, err)
	}
	if fs[0].GetDimension() != monitorv1.Dimension_DIMENSION_ACCOUNT || fs[1].GetDimension() != monitorv1.Dimension_DIMENSION_USER {
		t.Fatalf("unexpected dimensions: %v", fs)
	}
	if dimensionName(monitorv1.Dimension_DIMENSION_USER) != "user" {
		t.Fatal("user dimension has no name")
	}
	st := statsJSON(&monitorv1.Stats{Calls: 3, ActiveUsers: 2, ActiveAccounts: 1})
	if st["active_users"] != 2 || st["active_accounts"] != 1 {
		t.Fatalf("stats: %v", st)
	}
	if _, ok := statsJSON(&monitorv1.Stats{Calls: 3})["active_users"]; ok {
		t.Fatal("active_users shown without identified traffic")
	}
}
