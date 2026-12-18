package control

import (
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// TestConnectorMetricsAndStatus 对应 #439：连接器 intake/error/backpressure/last success
// 进入 /metrics，并提供 GET /api/v1/connectors 管理状态（不含 secret）。
func TestConnectorMetricsAndStatus(t *testing.T) {
	success := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	stats := []connector.Stats{{
		Name:    "ci",
		Type:    connector.TypeWebhook,
		Account: identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"},
		Health: connector.Health{
			Ready:       true,
			LastSuccess: success,
		},
		Intake:       11,
		Accepted:     9,
		Rejected:     2,
		Duplicates:   1,
		Errors:       2,
		Backpressure: 1,
		QueueDepth:   3,
		Nacks:        1,
		CursorErrors: 4,
	}}
	cfg := Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus {
			return nil
		},
		ConnectorStats: func() []connector.Stats { return stats },
	}
	_, base := startServer(t, cfg)
	status, body := get(t, base+"/metrics", "")
	if status != 200 {
		t.Fatalf("metrics = %d %s", status, body)
	}
	labels := `account="a",connector="ci",node="node-a",platform="onebot",tenant="t",type="webhook"`
	for _, want := range []string{
		`remilia_v2_connector_ready{` + labels + `} 1`,
		`remilia_v2_connector_intake_total{` + labels + `} 11`,
		`remilia_v2_connector_accepted_total{` + labels + `} 9`,
		`remilia_v2_connector_rejected_total{` + labels + `} 2`,
		`remilia_v2_connector_duplicates_total{` + labels + `} 1`,
		`remilia_v2_connector_errors_total{` + labels + `} 2`,
		`remilia_v2_connector_backpressure_total{` + labels + `} 1`,
		`remilia_v2_connector_queue_depth{` + labels + `} 3`,
		`remilia_v2_connector_last_success_timestamp_seconds{` + labels + `} 1.7976816e+09`,
		`remilia_v2_connector_nacks_total{` + labels + `} 1`,
		`remilia_v2_connector_cursor_errors_total{` + labels + `} 4`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}

	status, body = get(t, base+"/api/v1/connectors", "")
	if status != 200 {
		t.Fatalf("connectors = %d %s", status, body)
	}
	var resp connectorsResponse
	if err := jsonx.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode connectors: %v", err)
	}
	if resp.Node != "node-a" || len(resp.Connectors) != 1 {
		t.Fatalf("connectors response = %+v", resp)
	}
	got := resp.Connectors[0]
	if got.Name != "ci" || got.Type != connector.TypeWebhook || got.Intake != 11 ||
		got.Errors != 2 || got.Backpressure != 1 || !got.Health.LastSuccess.Equal(success) {
		t.Fatalf("connector status = %+v", got)
	}
}

func TestConnectorEndpointAbsentWithoutCallback(t *testing.T) {
	cfg := Config{Node: "node-a", Addr: "127.0.0.1:0"}
	_, base := startServer(t, cfg)
	if status, _ := get(t, base+"/api/v1/connectors", ""); status != 404 {
		t.Fatalf("connectors without callback = %d, want 404", status)
	}
}

func TestConnectorStatusJSONOmitsSecrets(t *testing.T) {
	status := connector.Stats{
		Name:    "feed",
		Type:    connector.TypePoll,
		Account: identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"},
		Health:  connector.Health{Ready: false, LastError: "connector: upstream error: http status 401 Unauthorized"},
	}
	raw, err := jsonx.Marshal(status)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, forbidden := range []string{"secret", "Authorization", "http://", "https://", "Bearer"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("status JSON contains %q: %s", forbidden, raw)
		}
	}
}
