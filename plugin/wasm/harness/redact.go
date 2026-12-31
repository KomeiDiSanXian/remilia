package harness

import (
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// harnessSecretPatterns 收集 harness 会话配置中声明的 secret（HTTP policy
// secrets + ConfigSchema secret + 键名启发式敏感值），并补充 JSON 转义形态，
// 保证 RunResult/CLI JSON 不泄露真实值（#915）。
func harnessSecretPatterns(httpSecrets map[string]string, schema []plugin.ConfigField, cfg map[string]any) []string {
	raw := make([]string, 0, len(httpSecrets)+4)
	for _, value := range httpSecrets {
		if value != "" {
			raw = append(raw, value)
		}
	}
	raw = append(raw, plugin.ConfigSecretsWithSchema(cfg, schema)...)
	seen := make(map[string]struct{}, len(raw)*4)
	add := func(value string) {
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	for _, secret := range raw {
		add(secret)
		current := secret
		for range 3 {
			encoded, err := jsonx.Marshal(current)
			if err != nil || len(encoded) < 2 || encoded[0] != '"' || encoded[len(encoded)-1] != '"' {
				break
			}
			escaped := string(encoded[1 : len(encoded)-1])
			if escaped == current {
				break
			}
			add(escaped)
			current = escaped
		}
	}
	out := make([]string, 0, len(seen))
	for pattern := range seen {
		out = append(out, pattern)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func redactHarnessText(text string, patterns []string) string {
	if text == "" || len(patterns) == 0 {
		return text
	}
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		text = strings.ReplaceAll(text, pattern, "[REDACTED]")
	}
	return text
}
