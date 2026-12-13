package app

import "testing"

const placementBase = `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`

// TestPlacementPolicyConfig 覆盖 placement 配置到 runtime 策略的映射。
func TestPlacementPolicyConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(placementBase + `
placement:
  node_labels:
    zone: edge-a
  capacity: 2
  accounts:
    "default/onebot/10001":
      labels:
        tier: hot
  affinity:
    - match_account_labels:
        tier: hot
  anti_affinity:
    - tenants: [spam]
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	policy := cfg.PlacementPolicy()
	if policy.Capacity != 2 || policy.NodeLabels["zone"] != "edge-a" {
		t.Fatalf("policy = %+v", policy)
	}
	labels := policy.AccountLabels["default/onebot/10001"]
	if labels["tier"] != "hot" {
		t.Fatalf("account labels = %+v", labels)
	}
	if len(policy.Affinity) != 1 || policy.Affinity[0].MatchAccountLabels["tier"] != "hot" {
		t.Fatalf("affinity = %+v", policy.Affinity)
	}
	if len(policy.AntiAffinity) != 1 || len(policy.AntiAffinity[0].Tenants) != 1 {
		t.Fatalf("anti-affinity = %+v", policy.AntiAffinity)
	}
	decision := policy.Decide(cfg.Accounts[0].AccountRef())
	if !decision.Allowed {
		t.Fatalf("account should be placeable: %+v", decision)
	}
}

// TestPlacementConfigValidation 覆盖 placement 配置的快速失败。
func TestPlacementConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "negative capacity",
			body: placementBase + `
placement:
  capacity: -1
`,
		},
		{
			name: "unknown account label",
			body: placementBase + `
placement:
  accounts:
    "default/onebot/missing":
      labels: {tier: hot}
`,
		},
		{
			name: "invalid account key",
			body: placementBase + `
placement:
  accounts:
    "bad-key":
      labels: {tier: hot}
`,
		},
		{
			name: "empty affinity selector",
			body: placementBase + `
placement:
  affinity:
    - tenants: []
`,
		},
		{
			name: "invalid selector account",
			body: placementBase + `
placement:
  anti_affinity:
    - accounts: ["bad"]
`,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(tt.body)); err == nil {
				t.Fatal("config should be rejected")
			}
		})
	}
}
