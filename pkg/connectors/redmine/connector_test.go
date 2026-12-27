package redmine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/synyx/tuwat/pkg/connectors"
	"github.com/synyx/tuwat/pkg/connectors/common"
)

func TestRedmineConnector(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
		res.WriteHeader(http.StatusOK)
		_, _ = res.Write([]byte(redmineApiMockResponse))
	}))
	defer func() { testServer.Close() }()

	cfg := Config{
		Tag: "test",
		HTTPConfig: common.HTTPConfig{
			URL: testServer.URL,
		},
	}

	var connector connectors.Connector = NewConnector(&cfg)
	alerts, err := connector.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if alerts == nil || len(alerts) != 1 {
		t.Error("There should be alerts")
	}
}

const redmineApiMockResponse = `
{
  "issues": [
    {
      "id": 7,
      "project": {
        "id": 5,
        "name": "Infrastruktur"
      },
      "tracker": {
        "id": 6,
        "name": "User Story"
      },
      "status": {
        "id": 2,
        "name": "work in progress"
      },
      "priority": {
        "id": 4,
        "name": "Normal"
      },
      "author": {
        "id": 1,
        "name": "Foo"
      },
      "assigned_to": {
        "id": 2,
        "name": "Bar"
      },
      "subject": "Security things",
      "description": "",
      "start_date": "2023-06-19",
      "due_date": "2023-06-19",
      "done_ratio": 54,
      "is_private": false,
      "estimated_hours": null,
      "created_on": "2023-06-12T10:08:19+02:00",
      "updated_on": "2023-06-28T16:53:24+02:00",
      "closed_on": null
    }
  ],
  "total_count": 1,
  "offset": 0,
  "limit": 25
}
`

func TestDueDates(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	// A 24-hour step from here would skip March 31 due to daylight saving.
	now := time.Date(2024, time.March, 30, 23, 30, 0, 0, zone)
	dates := []string{"2024-03-29", "2024-03-30", "2024-03-31", "2024-04-01", "2024-04-02", "2024-04-03"}

	const (
		warn = connectors.Warning
		crit = connectors.Critical
	)
	for _, tt := range []struct {
		name    string
		config  string
		through int
		want    []connectors.State
	}{
		{"defaults", "", 0, []connectors.State{crit, warn}},
		{"warning only", "WarningDaysBeforeDue = 2", 2, []connectors.State{crit, warn, warn, warn}},
		{"critical on due date", "CriticalDaysBeforeDue = 0", 0, []connectors.State{crit, crit}},
		{"critical only", "CriticalDaysBeforeDue = 1", 1, []connectors.State{crit, crit, crit}},
		{"both", "WarningDaysBeforeDue = 3\nCriticalDaysBeforeDue = 1", 3, []connectors.State{crit, crit, crit, warn, warn}},
		{"equal", "WarningDaysBeforeDue = 1\nCriticalDaysBeforeDue = 1", 1, []connectors.State{crit, crit, crit}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			if _, err := toml.Decode(tt.config, &cfg); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if got, want := q.Get("due_date"), "<="+dates[tt.through+1]; got != want {
					t.Errorf("due_date = %q, want %q", got, want)
				}
				if q.Get("assigned_to_id") != "me" || q.Get("status_id") != "open" {
					t.Errorf("unexpected filters: %v", q)
				}
				// Include invalid dates and a ticket beyond the requested window.
				issues := []issue{{}, {DueDate: "invalid"}}
				for _, date := range dates {
					issues = append(issues, issue{DueDate: date})
				}
				if err := json.NewEncoder(w).Encode(response{Issues: issues}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			cfg.URL = server.URL
			alerts, err := NewConnector(&cfg).collect(t.Context(), now)
			if err != nil {
				t.Fatal(err)
			}
			if len(alerts) != len(tt.want) {
				t.Fatalf("got %d alerts, want %d", len(alerts), len(tt.want))
			}
			for i, want := range tt.want {
				if got := alerts[i]; got.Labels["Due"] != dates[i] || got.State != want {
					t.Errorf("got %s %s, want %s %s", got.Labels["Due"], got.State, dates[i], want)
				}
			}
		})
	}
}

func TestNegativeDaysBeforeDue(t *testing.T) {
	for _, key := range []string{"WarningDaysBeforeDue", "CriticalDaysBeforeDue"} {
		var cfg Config
		if _, err := toml.Decode(key+" = -1", &cfg); err == nil {
			t.Errorf("expected a configuration error for negative %s", key)
		}
	}
}
