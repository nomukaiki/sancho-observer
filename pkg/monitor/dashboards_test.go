package monitor

import (
	"strings"
	"testing"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

const testServerID = "11111111-1111-1111-1111-111111111111"

func TestNormalizeDashboard(t *testing.T) {
	d := &monitorv1.Dashboard{Name: "  Ops  ", ServerId: testServerID, Widgets: []*monitorv1.Widget{
		{Type: monitorv1.WidgetType_WIDGET_TYPE_STAT},
		{Type: monitorv1.WidgetType_WIDGET_TYPE_BREAKDOWN, Dimension: monitorv1.Dimension_DIMENSION_TARGET, Width: 12},
		{Type: monitorv1.WidgetType_WIDGET_TYPE_EVENTS, Id: "fixed"},
	}}
	if err := NormalizeDashboard(d); err != nil {
		t.Fatal(err)
	}
	if d.Name != "Ops" || d.RangeSeconds != DefaultRangeSeconds {
		t.Fatalf("defaults: %v", d)
	}
	w := d.Widgets
	if w[0].Id == "" || w[0].Id == w[1].Id || w[2].Id != "fixed" {
		t.Fatalf("ids: %q %q %q", w[0].Id, w[1].Id, w[2].Id)
	}
	if w[0].Metric != monitorv1.Metric_METRIC_CALLS || w[0].Width != 6 || w[2].Metric != monitorv1.Metric_METRIC_UNSPECIFIED {
		t.Fatalf("widget defaults: %v", w)
	}

	cases := map[string]*monitorv1.Dashboard{
		"name":          {Name: " "},
		"range":         {Name: "x", RangeSeconds: 10},
		"server_id":     {Name: "x", ServerId: "nope"},
		"type":          {Name: "x", ServerId: testServerID, Widgets: []*monitorv1.Widget{{}}},
		"dimension":     {Name: "x", ServerId: testServerID, Widgets: []*monitorv1.Widget{{Type: monitorv1.WidgetType_WIDGET_TYPE_BREAKDOWN}}},
		"metric":        {Name: "x", ServerId: testServerID, Widgets: []*monitorv1.Widget{{Type: monitorv1.WidgetType_WIDGET_TYPE_TIME_SERIES, Metric: monitorv1.Metric_METRIC_DISTINCT_CLIENTS}}},
		"not supported": {Name: "x", ServerId: testServerID, Widgets: []*monitorv1.Widget{{Type: monitorv1.WidgetType_WIDGET_TYPE_EVENTS, Metric: monitorv1.Metric_METRIC_CALLS}}},
		"applies only":  {Name: "x", ServerId: testServerID, Widgets: []*monitorv1.Widget{{Type: monitorv1.WidgetType_WIDGET_TYPE_STAT, Dimension: monitorv1.Dimension_DIMENSION_TARGET}}},
		"width":         {Name: "x", ServerId: testServerID, Widgets: []*monitorv1.Widget{{Type: monitorv1.WidgetType_WIDGET_TYPE_STAT, Width: 13}}},
		"filter":        {Name: "x", ServerId: testServerID, Widgets: []*monitorv1.Widget{{Type: monitorv1.WidgetType_WIDGET_TYPE_STAT, Filters: []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_STATUS}}}}},
		"not unique":    {Name: "x", ServerId: testServerID, Widgets: []*monitorv1.Widget{{Id: "a", Type: monitorv1.WidgetType_WIDGET_TYPE_STAT}, {Id: "a", Type: monitorv1.WidgetType_WIDGET_TYPE_STAT}}},
		"set server_id": {Name: "x", Widgets: []*monitorv1.Widget{{Type: monitorv1.WidgetType_WIDGET_TYPE_STAT}}},
	}
	for want, d := range cases {
		err := NormalizeDashboard(d)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestWidgetsJSONRoundTrip(t *testing.T) {
	in := []*monitorv1.Widget{{Id: "a", Type: monitorv1.WidgetType_WIDGET_TYPE_TIME_SERIES, Metric: monitorv1.Metric_METRIC_LATENCY_P95,
		Dimension: monitorv1.Dimension_DIMENSION_CLIENT_NAME, Filters: []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_METHOD, Values: []string{"tools/call"}}}, Width: 8}}
	b, err := marshalWidgets(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := unmarshalWidgets(b)
	if err != nil || len(out) != 1 || out[0].GetMetric() != monitorv1.Metric_METRIC_LATENCY_P95 || out[0].GetFilters()[0].GetValues()[0] != "tools/call" {
		t.Fatalf("round trip: %s %v %v", b, out, err)
	}
}
