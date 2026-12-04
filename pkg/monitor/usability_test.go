package monitor

import (
	"strings"
	"testing"
	"time"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

func TestDiffCatalogVersions(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	v := func(hash string, h int, raw string) catalogVersion {
		return catalogVersion{hash: hash, firstSeen: t0.Add(time.Duration(h) * time.Hour), tools: parseCatalogTools(raw)}
	}
	versions := []catalogVersion{
		v("a", 0, `[{"name":"search","description":"Search.","input_schema":"{\"type\":\"object\",\"required\":[\"q\"]}"},{"name":"old"}]`),
		// Same schema with other key order and spacing; only "old" removed.
		v("b", 1, `[{"name":"search","description":"Search.","input_schema":"{ \"required\": [\"q\"], \"type\": \"object\" }"}]`),
		// Only prompts changed: no tool changes.
		v("c", 2, `[{"name":"search","description":"Search.","input_schema":"{\"type\":\"object\",\"required\":[\"q\"]}"}]`),
		v("d", 3, `[{"name":"search","title":"Web search","description":"Search the web.","output_schema":"{}"},{"name":"fetch"}]`),
	}
	got := diffCatalogVersions(versions)
	var lines []string
	for _, c := range got {
		lines = append(lines, c.GetTool()+":"+strings.Join(c.GetChanged(), ",")+"@"+c.GetCatalogHash()+"<"+c.GetPreviousCatalogHash())
	}
	want := "old:removed@b<a | fetch:added@d<c | search:title,description,input_schema,output_schema@d<c"
	if strings.Join(lines, " | ") != want {
		t.Fatalf("got  %s\nwant %s", strings.Join(lines, " | "), want)
	}
	if !got[2].GetTime().AsTime().Equal(t0.Add(3*time.Hour)) || got[2].GetDescriptionBefore() != "Search." || got[2].GetDescriptionAfter() != "Search the web." {
		t.Errorf("search change: %v", got[2])
	}
	if diffCatalogVersions(versions[:1]) != nil {
		t.Error("the first catalog is the baseline, not a change")
	}
	if canonicalJSON("not json") != "not json" || canonicalJSON(" ") != "" || canonicalJSON(`{"b":1.50,"a":"<x>"}`) != `{"a":"<x>","b":1.50}` {
		t.Error("canonicalJSON")
	}
}

func TestUsabilityFlags(t *testing.T) {
	kinds := func(u *monitorv1.ToolUsability) string {
		finishUsability(u)
		var s []string
		for _, f := range u.GetFlags() {
			s = append(s, f.GetKind()+"="+f.GetSeverity())
		}
		return strings.Join(s, ",")
	}
	if got := kinds(&monitorv1.ToolUsability{Calls: 19, InvalidParams: 19}); got != "" {
		t.Errorf("below minimum calls: %s", got)
	}
	if got := kinds(&monitorv1.ToolUsability{Calls: 100, InvalidParams: 5, InputRequired: 20, ResponseBytesP95: 40000}); got != "invalid_params=warning,input_required=info,large_results=warning" {
		t.Errorf("warnings: %s", got)
	}
	if got := kinds(&monitorv1.ToolUsability{Calls: 100, InvalidParams: 20, FailedInSessions: 10, Retries: 5, Hops: 3, ResponseBytesP95: 100000}); got != "invalid_params=critical,retries=warning,wrong_tool_hops=info,large_results=critical" {
		t.Errorf("critical: %s", got)
	}
	u := &monitorv1.ToolUsability{Calls: 100, FailedInSessions: 9, Retries: 9, ResponseBytesP50: 401}
	if got := kinds(u); got != "" || u.GetResponseTokensP50() != 100 || u.GetRetryRate() != 1 {
		t.Errorf("few failures: %s %v", got, u)
	}
}
