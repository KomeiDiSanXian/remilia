package app

import (
	"bytes"
	"errors"
	"io"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/control"
)

const (
	// configRedactedValue 与 control 审计脱敏占位符保持一致。
	configRedactedValue = "[redacted]"
	// maxConfigDiffValueRunes 限制单个非敏感值的审计长度，避免大配置撑爆审计行。
	maxConfigDiffValueRunes = 256
)

type configSectionSpec struct {
	name string
	// fields 是该顶层段覆盖的 Config 字段名；新增 Config 字段时必须同步加入
	// 对应段（或在 ignoredConfigFields 中显式说明忽略原因）。
	fields  []string
	changed func(old, next *Config) bool
}

// ignoredConfigFields 显式列出不属于独立 YAML 顶层配置段的 Config 内部字段。
// TestConfigSectionSpecsCoverAllTopLevelConfigFields 会校验每个字段要么被
// configSectionSpecs 覆盖，要么在此登记原因，避免新增配置段漏报。
var ignoredConfigFields = map[string]string{
	"secretMeta": "内部密钥解析元数据，由 secrets 段与解析选项派生，不是独立配置段",
}

// configSectionSpecs 是顶层配置段的固定顺序；新增配置段时必须同步加入，
// 避免 restart_required/审计差异漏报。
var configSectionSpecs = []configSectionSpec{
	{"version", []string{"Version"}, func(old, next *Config) bool { return old.Version != next.Version }},
	{"node", []string{"Node"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Node, next.Node) }},
	{"logging", []string{"Logging"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Logging, next.Logging) }},
	{"reload", []string{"Reload"}, func(old, next *Config) bool { return old.Reload != next.Reload }},
	{"accounts", []string{"Accounts"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Accounts, next.Accounts) }},
	{"ha", []string{"HA"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.HA, next.HA) }},
	{"state", []string{"State"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.State, next.State) }},
	{"media", []string{"Media"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Media, next.Media) }},
	{"identity", []string{"Identity"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Identity, next.Identity) }},
	{"dlq", []string{"DLQ"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.DLQ, next.DLQ) }},
	{"i18n", []string{"I18N"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.I18N, next.I18N) }},
	{"admin", []string{"Admin"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Admin, next.Admin) }},
	{"observability", []string{"Observability"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Observability, next.Observability) }},
	{"placement", []string{"Placement"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Placement, next.Placement) }},
	{"tui", []string{"TUI"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.TUI, next.TUI) }},
	{"egress", []string{"Egress"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Egress, next.Egress) }},
	{"qos", []string{"QoS"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.QoS, next.QoS) }},
	{"replay", []string{"Replay"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Replay, next.Replay) }},
	{"scheduler", []string{"Scheduler"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Scheduler, next.Scheduler) }},
	{"plugins", []string{"Plugins", "PluginTrust", "PluginRegistry"}, func(old, next *Config) bool {
		// plugins.trust/plugins.registry 在 ParseConfig 中被提取到 PluginTrust/
		// PluginRegistry 并保留键删除；只比较 Plugins 会漏报这些变更。
		return !reflect.DeepEqual(old.Plugins, next.Plugins) ||
			!reflect.DeepEqual(old.PluginTrust, next.PluginTrust) ||
			!reflect.DeepEqual(old.PluginRegistry, next.PluginRegistry)
	}},
	{"external_plugins", []string{"ExternalPlugins"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.ExternalPlugins, next.ExternalPlugins) }},
	{"secrets", []string{"Secrets"}, func(old, next *Config) bool { return !reflect.DeepEqual(old.Secrets, next.Secrets) }},
}

// ChangedConfigSections 返回 old 与 next 之间发生变化的所有顶层配置段（固定顺序）。
func ChangedConfigSections(old, next *Config) []string {
	if old == nil || next == nil {
		return nil
	}
	var out []string
	for _, spec := range configSectionSpecs {
		if spec.changed(old, next) {
			out = append(out, spec.name)
		}
	}
	return out
}

// RestartRequiredConfigSections 返回 old 与 next 之间发生变化且需要重启才能生效的
// 顶层配置段；可热加载子集只有 logging.* 与仅涉及订阅密钥轮换的 egress.*。
// 其余顶层段（包括 version/replay/scheduler）变化都按重启专属段报告。
func RestartRequiredConfigSections(old, next *Config) []string {
	if old == nil || next == nil {
		return nil
	}
	var out []string
	for _, spec := range configSectionSpecs {
		if spec.name == "logging" {
			continue
		}
		if spec.name == "egress" && SecretOnlyEgressChange(old, next) {
			continue
		}
		if spec.changed(old, next) {
			out = append(out, spec.name)
		}
	}
	return out
}

// HotAppliedConfigSections 返回本次变更中通过热加载路径实际应用的可热加载段。
func HotAppliedConfigSections(old, next *Config) []string {
	if old == nil || next == nil {
		return nil
	}
	var out []string
	if !reflect.DeepEqual(old.Logging, next.Logging) {
		out = append(out, "logging")
	}
	if SecretOnlyEgressChange(old, next) {
		out = append(out, "egress")
	}
	return out
}

// SecretOnlyEgressChange 报告 egress 段是否只有订阅 secret/secret_previous 变化。
func SecretOnlyEgressChange(old, next *Config) bool {
	if old == nil || next == nil {
		return false
	}
	if reflect.DeepEqual(old.Egress, next.Egress) {
		return false
	}
	return reflect.DeepEqual(egressWithoutSecrets(old.Egress), egressWithoutSecrets(next.Egress))
}

func egressWithoutSecrets(cfg EgressConfig) EgressConfig {
	out := cfg
	if len(cfg.Subscriptions) > 0 {
		out.Subscriptions = make([]EgressSubscriptionConfig, len(cfg.Subscriptions))
		copy(out.Subscriptions, cfg.Subscriptions)
		for i := range out.Subscriptions {
			out.Subscriptions[i].Secret = ""
			out.Subscriptions[i].SecretPrevious = ""
		}
	}
	return out
}

// RestartRequiredDiagnostics 为每个需要重启的配置段给出可读诊断（不含敏感值）。
func RestartRequiredDiagnostics(old, next *Config) []string {
	sections := RestartRequiredConfigSections(old, next)
	if len(sections) == 0 {
		return nil
	}
	out := make([]string, 0, len(sections))
	for _, section := range sections {
		out = append(out, restartRequiredDiagnostic(section))
	}
	return out
}

func restartRequiredDiagnostic(section string) string {
	section = strings.TrimSpace(section)
	switch section {
	case "accounts":
		return "accounts: account/transport credentials or connector secrets changed; restart required (runtime transports are not hot-reloaded)"
	case "plugins":
		return "plugins: plugin/trust/registry/updater configuration or keys changed; restart required"
	case "secrets":
		return "secrets: provider or encryption configuration changed; restart required"
	case "admin":
		return "admin: admin tokens/listeners/audit paths changed; restart required"
	case "egress":
		return "egress: non-secret egress settings changed; restart required (only subscription secrets hot-reload)"
	case "scheduler":
		return "scheduler: scheduler configuration changed; restart required (scheduler jobs/timezone/limits are loaded at startup)"
	case "replay":
		return "replay: replay configuration changed; restart required (remilia-replay reads replay defaults at startup)"
	case "version":
		return "version: configuration schema version changed; restart required"
	case "state", "media":
		return section + ": encryption/backend configuration changed; restart required"
	default:
		return section + ": configuration changed; restart required"
	}
}

// IsSensitiveConfigKey 报告配置键名是否属于凭据/密钥类字段。
//
// 这是保守判定：宁可多脱敏也不让 token/secret/password/key/header 类值进入
// 响应、审计或日志。未知插件配置里的敏感键也会被覆盖。
func IsSensitiveConfigKey(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	if normalized == "" {
		return false
	}
	for _, needle := range []string{
		"token", "secret", "password", "passwd", "credential",
		"api_key", "apikey", "access_key", "private_key", "encrypt_key",
		"authorization", "cookie",
	} {
		if strings.Contains(normalized, needle) {
			return true
		}
	}
	switch {
	case normalized == "key", strings.HasSuffix(normalized, "_key"), strings.HasSuffix(normalized, "-key"),
		strings.HasSuffix(normalized, ".key"):
		return true
	case strings.Contains(normalized, "header"):
		return true
	case normalized == "username", strings.HasSuffix(normalized, "_username"):
		return true
	case normalized == "auth", strings.HasSuffix(normalized, "_auth"):
		return true
	default:
		return false
	}
}

type yamlConfigLeaf struct {
	value     string
	sensitive bool
	isString  bool
}

// flattenConfigYAML 把 YAML 文档展开成“路径 -> 标量叶子”的表。
//
// 解析失败/空文档返回空表；展开失败返回 nil 以便调用方区分（不输出猜测差异）。
func flattenConfigYAML(raw []byte) map[string]yamlConfigLeaf {
	out := make(map[string]yamlConfigLeaf)
	if len(bytes.TrimSpace(raw)) == 0 {
		return out
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var root yaml.Node
	if err := dec.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return out
		}
		return nil
	}
	var walk func(node *yaml.Node, path []string, sensitive bool)
	walk = func(node *yaml.Node, path []string, sensitive bool) {
		if node == nil {
			return
		}
		if node.Kind == yaml.AliasNode {
			walk(node.Alias, path, sensitive)
			return
		}
		if node.Kind == yaml.DocumentNode {
			for _, child := range node.Content {
				walk(child, path, sensitive)
			}
			return
		}
		switch node.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				keyNode, valueNode := node.Content[i], node.Content[i+1]
				key := keyNode.Value
				childPath := append(append([]string(nil), path...), key)
				childSensitive := sensitive
				if !isConfigSchemaFieldName(path, key) && IsSensitiveConfigKey(key) {
					childSensitive = true
				}
				walk(valueNode, childPath, childSensitive)
			}
		case yaml.SequenceNode:
			for i, child := range node.Content {
				childPath := append(append([]string(nil), path...), "["+strconv.Itoa(i)+"]")
				walk(child, childPath, sensitive)
			}
		case yaml.ScalarNode:
			pathString := joinConfigPath(path)
			leafSensitive := sensitive || sensitiveConfigPath(pathString)
			if (len(path) == 0 || !isConfigSchemaFieldName(path[:len(path)-1], path[len(path)-1])) && IsSensitiveConfigKey(pathString) {
				leafSensitive = true
			}
			out[pathString] = yamlConfigLeaf{
				value:     node.Value,
				sensitive: leafSensitive,
				isString:  node.Tag == "!!str",
			}
		}
	}
	walk(&root, nil, false)
	return out
}

// isConfigSchemaFieldName 判断路径是否位于 external_plugins[].config_schema 定义中且
// 当前键是字段名元数据（key / required_if.key / when.key）；这些值是配置键名而非秘密值。
func isConfigSchemaFieldName(path []string, key string) bool {
	if key != "key" {
		return false
	}
	for i := 0; i+1 < len(path); i++ {
		if path[i] == "config_schema" && strings.HasPrefix(path[i+1], "[") {
			return true
		}
	}
	return false
}

// sensitiveConfigPath 标记路径本身属于敏感值（如对象存储 endpoint 按秘密端点
// 处理，配置差异/审计只显示 [redacted]）。
func sensitiveConfigPath(path string) bool {
	return path == "media.object_store.endpoint"
}

func joinConfigPath(segments []string) string {
	var builder strings.Builder
	for _, segment := range segments {
		if strings.HasPrefix(segment, "[") {
			builder.WriteString(segment)
			continue
		}
		if builder.Len() > 0 {
			builder.WriteByte('.')
		}
		builder.WriteString(segment)
	}
	return builder.String()
}

func truncateConfigValue(value string) string {
	runes := []rune(value)
	if len(runes) <= maxConfigDiffValueRunes {
		return value
	}
	return string(runes[:maxConfigDiffValueRunes]) + "..."
}

// ConfigYAMLDiff 返回两份原始 YAML 配置之间的脱敏叶子差异。
//
// 使用未展开环境变量的原始 YAML 文本，因此 `${ENV}` 占位符保持原样，敏感字段
// 统一替换为 [redacted]；结果按路径排序，保证响应/审计可重复。
func ConfigYAMLDiff(previousRaw, nextRaw []byte) []control.ConfigChange {
	previous := flattenConfigYAML(previousRaw)
	next := flattenConfigYAML(nextRaw)
	if previous == nil || next == nil {
		return nil
	}
	keys := make(map[string]struct{}, len(previous)+len(next))
	for key := range previous {
		keys[key] = struct{}{}
	}
	for key := range next {
		keys[key] = struct{}{}
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)

	var changes []control.ConfigChange
	for _, path := range ordered {
		oldLeaf, oldOK := previous[path]
		newLeaf, newOK := next[path]
		if oldOK && newOK && oldLeaf.value == newLeaf.value && oldLeaf.sensitive == newLeaf.sensitive {
			continue
		}
		if !oldOK && !newOK {
			continue
		}
		sensitive := (oldOK && oldLeaf.sensitive) || (newOK && newLeaf.sensitive) || IsSensitiveConfigKey(path) || sensitiveConfigPath(path)
		change := control.ConfigChange{Path: path}
		if sensitive {
			change.Redacted = true
			if oldOK {
				change.Previous = configRedactedValue
			}
			if newOK {
				change.Current = configRedactedValue
			}
		} else {
			if oldOK {
				change.Previous = truncateConfigValue(oldLeaf.value)
			}
			if newOK {
				change.Current = truncateConfigValue(newLeaf.value)
			}
		}
		changes = append(changes, change)
	}
	return changes
}

// CollectConfigSecretsFromYAML 从原始 YAML 中收集敏感字段值（含 ${ENV} 展开后的值）。
//
// 用于在配置校验/应用失败时对返回错误与审计日志做兜底脱敏，确保即使错误文本
// 引用了配置值也不会泄露密钥。环境变量展开在已解析的标量节点上执行（#918），
// 因此环境变量中的 YAML 元字符不会影响敏感值提取。
func CollectConfigSecretsFromYAML(raw []byte) []string {
	seen := make(map[string]struct{})
	collectSensitiveLeafValues(raw, seen)
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		// 语法错误时保留旧的尽力而为脱敏路径；正常配置走标量节点展开。
		if len(bytes.TrimSpace(raw)) > 0 {
			collectSensitiveLeafValues([]byte(os.ExpandEnv(string(raw))), seen)
		}
	} else if expandConfigEnvNode(&root) {
		if encoded, err := yaml.Marshal(&root); err == nil {
			collectSensitiveLeafValues(encoded, seen)
		}
	}
	return sortedSecretValues(seen)
}

// CollectConfigSecrets 从已解析的配置中收集敏感字段值。
func CollectConfigSecrets(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	collectSensitiveLeafValues(raw, seen)
	if cfg.secretMeta != nil {
		for _, value := range cfg.secretMeta.values {
			if value != "" {
				seen[value] = struct{}{}
			}
		}
	}
	// #425：插件 ConfigSchema 中声明为 secret / type=secret 的配置值也纳入脱敏集合。
	for _, ep := range cfg.ExternalPlugins {
		name := strings.TrimSpace(ep.Name)
		if name == "" {
			continue
		}
		values := cfg.Plugins[name]
		if len(values) == 0 {
			continue
		}
		for _, field := range ep.ConfigSchema {
			if !field.IsSecret() {
				continue
			}
			if value, ok := values[field.Key].(string); ok && value != "" {
				seen[value] = struct{}{}
			}
		}
	}
	return sortedSecretValues(seen)
}
func collectSensitiveLeafValues(raw []byte, seen map[string]struct{}) {
	leaves := flattenConfigYAML(raw)
	for _, leaf := range leaves {
		if leaf.sensitive && leaf.isString && leaf.value != "" && leaf.value != configRedactedValue {
			seen[leaf.value] = struct{}{}
		}
	}
}

func sortedSecretValues(seen map[string]struct{}) []string {
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for secret := range seen {
		out = append(out, secret)
	}
	sort.Strings(out)
	return out
}

// RedactSecrets 把文本中出现的敏感值替换为 [redacted]（优先匹配较长值）。
func RedactSecrets(text string, secrets []string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	ordered := make([]string, 0, len(secrets))
	seen := make(map[string]struct{}, len(secrets))
	for _, secret := range secrets {
		if secret == "" || secret == configRedactedValue {
			continue
		}
		if _, ok := seen[secret]; ok {
			continue
		}
		seen[secret] = struct{}{}
		ordered = append(ordered, secret)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	for _, secret := range ordered {
		text = strings.ReplaceAll(text, secret, configRedactedValue)
	}
	return text
}

// sanitizeConfigChanges 对差异做兜底脱敏：即使非敏感字段里出现了旧/新配置的
// 密钥值，也会被替换并标记 Redacted。
func sanitizeConfigChanges(changes []control.ConfigChange, secrets []string) []control.ConfigChange {
	if len(changes) == 0 {
		return changes
	}
	out := make([]control.ConfigChange, len(changes))
	for i, change := range changes {
		change.Path = RedactSecrets(change.Path, secrets)
		if !change.Redacted {
			previous := RedactSecrets(change.Previous, secrets)
			current := RedactSecrets(change.Current, secrets)
			if previous != change.Previous || current != change.Current {
				change.Redacted = true
			}
			change.Previous = previous
			change.Current = current
		}
		out[i] = change
	}
	return out
}
