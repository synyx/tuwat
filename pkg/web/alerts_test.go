package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/benbjohnson/clock"

	"github.com/synyx/tuwat/pkg/aggregation"
	"github.com/synyx/tuwat/pkg/config"
	"github.com/synyx/tuwat/pkg/connectors"
)

func TestRendering(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.com/foo", nil)
	w := httptest.NewRecorder()

	cfg := &config.Config{}
	agg := aggregation.NewAggregator(cfg, clock.NewMock())
	wh := NewWebHandler(cfg, agg)

	renderer := wh.baseRenderer(req, "test", "_base.gohtml", "alerts.gohtml")
	clk := clock.New()
	alerts := []aggregation.Alert{
		{
			Id:      "asdf",
			Where:   "where",
			Tag:     "tag",
			What:    "what",
			Details: "details",
			When:    clk.Now(),
			Status:  connectors.Warning.String(),
		},
	}
	aggregate := aggregation.Aggregate{
		CheckTime: clk.Now(),
		Alerts:    alerts,
	}
	renderer(w, 200, webContent{Content: aggregate})
}

func TestDashboardListFollowsReconfiguration(t *testing.T) {
	dashboards := func(names ...string) map[string]*config.Dashboard {
		d := map[string]*config.Dashboard{"": {}}
		for _, name := range names {
			d[name] = &config.Dashboard{Name: name}
		}
		return d
	}

	cfg := &config.Config{Dashboards: dashboards("kept", "removed")}
	agg := aggregation.NewAggregator(cfg, clock.NewMock())
	wh := NewWebHandler(cfg, agg)

	page := func() string {
		w := httptest.NewRecorder()
		wh.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		return w.Body.String()
	}

	if body := page(); !strings.Contains(body, "/alerts/kept") || !strings.Contains(body, "/alerts/removed") {
		t.Fatal("dashboards missing before reconfiguration", body)
	}

	agg.Reconfigure(&config.Config{Dashboards: dashboards("kept", "added")})

	body := page()
	if !strings.Contains(body, "/alerts/kept") || !strings.Contains(body, "/alerts/added") {
		t.Error("configured dashboards missing", body)
	}
	if strings.Contains(body, "/alerts/removed") {
		t.Error("removed dashboard still listed", body)
	}
}
