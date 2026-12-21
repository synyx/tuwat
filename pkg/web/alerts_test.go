package web

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/benbjohnson/clock"

	"github.com/synyx/tuwat/pkg/aggregation"
	"github.com/synyx/tuwat/pkg/config"
	"github.com/synyx/tuwat/pkg/connectors"
)

func TestMissingAlertTime(t *testing.T) {
	cfg := &config.Config{}
	wh := NewWebHandler(cfg, aggregation.NewAggregator(cfg, clock.NewMock()))
	now := time.Now()
	data := aggregation.Aggregate{
		CheckTime: now,
		Alerts:    []aggregation.Alert{{What: "missing"}, {What: "known", When: now.Add(-time.Hour)}},
	}
	for _, page := range []struct{ base, alerts string }{
		{"_base.gohtml", "alerts.gohtml"},
		{"_plain.gohtml", "alerts_plain.gohtml"},
	} {
		t.Run(page.alerts, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/alerts", nil)
			w := httptest.NewRecorder()
			render := wh.baseRenderer(req, "test", page.base, page.alerts)
			render(w, 200, webContent{Content: data})
			body := w.Body.String()
			if !strings.Contains(body, "unknown") || strings.Contains(body, "0001-01-01") || !strings.Contains(body, "60m") {
				t.Errorf("expected unknown and 60m without a zero timestamp, got %s", body)
			}
		})
	}
}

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
