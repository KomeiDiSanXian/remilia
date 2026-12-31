package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

// ParseOptions 控制 ParseConfigWithOptions 的可注入行为（#429）。
type ParseOptions struct {
	// Offline 为 true 时跳过外部 provider 解析（保留引用占位），用于 doctor 离线自检。
	Offline bool
	// HTTPClient 供外部 HTTP provider（vault）使用；nil 使用默认客户端。
	HTTPClient *http.Client
	// Now 可注入时间源（过期密钥判定）；nil 使用 time.Now。
	Now func() time.Time
}

// SecretRefInfo 是一条配置密钥引用的解析元数据（不含密钥值）。
type SecretRefInfo struct {
	Path     string `json:"path"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	Resolved bool   `json:"resolved"`
	Pending  bool   `json:"pending,omitempty"`
	Local    bool   `json:"local"`
}

type secretMeta struct {
	refs    []SecretRefInfo
	values  []string
	offline bool
}

// LoadConfig 读取并填充默认值。
func LoadConfig(path string) (*Config, error) {
	return LoadConfigWithOptions(path, ParseOptions{})
}

// LoadConfigWithOptions 是 LoadConfig 的可注入版本。
func LoadConfigWithOptions(path string, opts ParseOptions) (*Config, error) {
	if path == "" {
		return nil, errors.New("config path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfigWithOptions(data, opts)
}

// LoadConfigForDoctor 以离线模式加载配置：解析本地 env/file 引用、静态校验 provider
// 与加密配置，但不发起任何外部 provider 网络请求。
func LoadConfigForDoctor(path string) (*Config, error) {
	return LoadConfigWithOptions(path, ParseOptions{Offline: true})
}

// ParseConfig 解析、填充默认值并校验配置字节。
//
// LoadConfig 与配置热加载共用这一条路径：热加载只会在本函数返回 nil 时
// 才应用新配置，因此启动校验与运行期校验的语义完全一致。
// 支持 ${VAR}/$VAR 环境变量展开（与 v1 一致，缺失变量展开为空）以及
// secret:<provider>/<name>[@<version>] 密钥引用解析。
func ParseConfig(data []byte) (*Config, error) {
	return ParseConfigWithOptions(data, ParseOptions{})
}

// ParseConfigWithOptions 是 ParseConfig 的可注入版本（离线解析/测试时钟）。
func ParseConfigWithOptions(raw []byte, opts ParseOptions) (*Config, error) {
	rawSensitive := CollectConfigSecretsFromYAML(raw)
	// #918：先把原始 YAML 解析为节点树，再仅在标量节点上展开环境变量。
	// 与 v1 一致支持 ${VAR}/$VAR（缺失变量展开为空），但环境变量值中的
	// YAML 元字符/换行只作为标量值保留，不会改变文档结构。
	var root yaml.Node
	rootDec := yaml.NewDecoder(bytes.NewReader(raw))
	rootErr := rootDec.Decode(&root)
	if rootErr != nil && !errors.Is(rootErr, io.EOF) {
		return nil, fmt.Errorf("config: %s", secret.Redact(rootErr.Error(), rawSensitive...))
	}
	envChanged := false
	if rootErr == nil {
		envChanged = expandConfigEnvNode(&root)
	}
	nodeIDProvided := yamlNodeContainsNodeID(&root)

	decodeStrict := func(data []byte) (*Config, error) {
		var cfg Config
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return &cfg, nil
	}
	source := raw
	if envChanged {
		encoded, err := yaml.Marshal(&root)
		if err != nil {
			return nil, fmt.Errorf("config: re-encode env-expanded config: %w", err)
		}
		source = encoded
	}
	cfg, err := decodeStrict(source)
	if err != nil {
		return nil, fmt.Errorf("config: %s", secret.Redact(err.Error(), rawSensitive...))
	}
	resolver, err := secret.NewResolver(cfg.Secrets, secret.ResolverOptions{
		HTTPClient: opts.HTTPClient,
		Now:        opts.Now,
		Offline:    opts.Offline,
	})
	if err != nil {
		return nil, fmt.Errorf("config: secrets: %s", secret.Redact(err.Error(), rawSensitive...))
	}
	meta, resolvedValues, resolvedAny, resolveErr := resolveConfigSecretRefs(&root, resolver, opts.Offline)
	if resolveErr != nil {
		return nil, secret.RedactError(resolveErr, rawSensitive...)
	}
	if resolvedAny {
		encoded, err := yaml.Marshal(meta.root)
		if err != nil {
			return nil, fmt.Errorf("config: re-encode resolved secrets: %w", err)
		}
		next, err := decodeStrict(encoded)
		if err != nil {
			return nil, fmt.Errorf("config: %s", secret.Redact(err.Error(), append(rawSensitive, resolvedValues...)...))
		}
		cfg = next
	}
	cfg.secretMeta = &secretMeta{refs: meta.refs, offline: opts.Offline}
	secrets := append(append([]string(nil), rawSensitive...), resolvedValues...)

	fail := func(err error) (*Config, error) {
		return nil, errors.New(secret.Redact(err.Error(), secrets...))
	}
	// #700：显式配置但为空的 node.id 必须拒绝（省略 node.id 才使用保留自动
	// 回退 ID）；避免空串/环境变量缺失静默落入共享 namespace。
	if nodeIDProvided && strings.TrimSpace(cfg.Node.ID) == "" {
		return fail(errors.New("config: node.id must not be empty when node.id is configured; omit node.id to use the reserved automatic fallback or set a canonical node.id"))
	}
	if err := extractPluginTrust(cfg); err != nil {
		return fail(err)
	}
	if err := extractPluginRegistry(cfg); err != nil {
		return fail(err)
	}
	cfg.applyDefaults()
	// 收集配置中明文敏感字段（例如 env 展开后的 token）与解析值一起参与脱敏。
	secrets = append(secrets, CollectConfigSecrets(cfg)...)
	for _, value := range cfg.Secrets.Encryption.Keys {
		if value.Key != "" {
			secrets = append(secrets, value.Key)
		}
	}
	if cfg.Secrets.Providers.Vault.Token != "" {
		secrets = append(secrets, cfg.Secrets.Providers.Vault.Token)
	}
	secrets = uniqueNonEmpty(secrets)
	variants := make([]string, 0, len(secrets))
	for _, value := range secrets {
		variants = append(variants, value)
		if lower := strings.ToLower(value); lower != value {
			variants = append(variants, lower)
		}
	}
	cfg.secretMeta.values = uniqueNonEmpty(variants)
	secrets = cfg.SecretValues()
	if err := cfg.validate(); err != nil {
		return nil, errors.New(secret.Redact(err.Error(), secrets...))
	}
	return cfg, nil
}

// expandConfigEnvNode 在已解析的 YAML 标量节点上执行 ${VAR}/$VAR 展开（#918）。
//
// 标量节点保持为单个标量值：环境变量值中的 #、": "、引号、反斜杠、换行与
// 制表符都会按字面值保留，不会产生新映射键或改变文档结构。未加引号的普通
// 标量在展开后若仍是单一纯 YAML 标量（例如 8080/true），则沿用原解析器的
// 类型解析结果以兼容旧语义；否则按字符串安全引用。别名指向的锚点只展开一次。
func expandConfigEnvNode(root *yaml.Node) bool {
	if root == nil {
		return false
	}
	visited := make(map[*yaml.Node]bool)
	changed := false
	var walk func(node *yaml.Node, isKey bool)
	walk = func(node *yaml.Node, isKey bool) {
		if node == nil || visited[node] {
			return
		}
		visited[node] = true
		switch node.Kind {
		case yaml.DocumentNode:
			for _, child := range node.Content {
				walk(child, false)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				walk(node.Content[i], true)
				walk(node.Content[i+1], false)
			}
		case yaml.SequenceNode:
			for _, child := range node.Content {
				walk(child, false)
			}
		case yaml.AliasNode:
			if node.Alias != nil {
				walk(node.Alias, isKey)
			}
		case yaml.ScalarNode:
			if !strings.Contains(node.Value, "$") {
				return
			}
			expanded := os.ExpandEnv(node.Value)
			if expanded == node.Value {
				return
			}
			changed = true
			node.Value = expanded
			if isKey {
				node.Tag = "!!str"
				node.Style = yaml.DoubleQuotedStyle
				return
			}
			if node.Tag != "" && node.Tag != "!!str" {
				return
			}
			if node.Style == 0 {
				if expanded == "" {
					node.Tag = "!!null"
					return
				}
				if tag := resolvePlainYAMLNodeTag(expanded); tag != "" {
					node.Tag = tag
					if tag != "!!str" {
						return
					}
				}
			}
			node.Tag = "!!str"
			node.Style = yaml.DoubleQuotedStyle
		}
	}
	walk(root, false)
	return changed
}

// resolvePlainYAMLNodeTag 仅对“整体仍是一个纯标量且值未被截断/改写”的展开值
// 复用 YAML 类型解析（int/float/bool/null/timestamp），避免破坏旧行为；
// 含注释符、映射分隔符或换行的值返回空串，由调用方按字符串保留。
func resolvePlainYAMLNodeTag(value string) string {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(value), &doc); err != nil {
		return ""
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return ""
	}
	scalar := doc.Content[0]
	if scalar.Kind != yaml.ScalarNode || scalar.Value != value || scalar.Anchor != "" || scalar.Alias != nil {
		return ""
	}
	switch scalar.Tag {
	case "!!int", "!!float", "!!bool", "!!null", "!!timestamp":
		return scalar.Tag
	default:
		return ""
	}
}

// yamlNodeContainsNodeID 报告已解析 YAML 中是否显式出现 node.id 键（#700）。
// 用于区分“省略 node.id 使用自动回退”与“显式配置空 node.id 必须拒绝”。
func yamlNodeContainsNodeID(root *yaml.Node) bool {
	if root == nil {
		return false
	}
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return false
		}
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "node" {
			continue
		}
		node := root.Content[i+1]
		if node.Kind == yaml.AliasNode && node.Alias != nil {
			node = node.Alias
		}
		if node.Kind != yaml.MappingNode {
			return false
		}
		for j := 0; j+1 < len(node.Content); j += 2 {
			if node.Content[j].Value == "id" {
				return true
			}
		}
	}
	return false
}

type yamlResolutionResult struct {
	root *yaml.Node
	refs []SecretRefInfo
}

func resolveConfigSecretRefs(root *yaml.Node, resolver *secret.Resolver, offline bool) (yamlResolutionResult, []string, bool, error) {
	if root == nil {
		root = &yaml.Node{}
	}
	result := yamlResolutionResult{root: root}
	var values []string
	changed := false
	cache := make(map[string]secret.Value)
	var walk func(node *yaml.Node, path string, inProviders bool) error
	walk = func(node *yaml.Node, path string, inProviders bool) error {
		if node == nil {
			return nil
		}
		switch node.Kind {
		case yaml.DocumentNode:
			for _, child := range node.Content {
				if err := walk(child, path, inProviders); err != nil {
					return err
				}
			}
		case yaml.AliasNode:
			if node.Alias != nil {
				return walk(node.Alias, path, inProviders)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				keyNode, valueNode := node.Content[i], node.Content[i+1]
				key := keyNode.Value
				childPath := key
				if path != "" {
					childPath = path + "." + key
				}
				childInProviders := inProviders || childPath == "secrets.providers" || strings.HasPrefix(childPath, "secrets.providers.")
				if err := walk(valueNode, childPath, childInProviders); err != nil {
					return err
				}
			}
		case yaml.SequenceNode:
			for i, child := range node.Content {
				childPath := fmt.Sprintf("%s[%d]", path, i)
				if path == "" {
					childPath = fmt.Sprintf("[%d]", i)
				}
				if err := walk(child, childPath, inProviders); err != nil {
					return err
				}
			}
		case yaml.ScalarNode:
			if node.Tag != "!!str" {
				return nil
			}
			raw := node.Value
			if !secret.IsRefCandidate(raw) {
				return nil
			}
			if inProviders {
				return fmt.Errorf("config: %s: secret references are not supported under secrets.providers", path)
			}
			ref, err := secret.ParseRef(raw)
			if err != nil {
				return secret.ResolveErrorPath(path, err)
			}
			local := resolver.IsLocal(ref.Provider)
			info := SecretRefInfo{
				Path:     path,
				Provider: ref.Provider,
				Name:     ref.Name,
				Version:  ref.Version,
				Local:    local,
			}
			if offline && !local {
				info.Pending = true
				result.refs = append(result.refs, info)
				return nil
			}
			value, ok := cache[ref.Key()]
			if !ok {
				ctx, cancel := context.WithCancel(context.Background())
				value, err = resolver.ResolveRef(ctx, ref)
				cancel()
				if err != nil {
					return secret.ResolveErrorPath(path, err)
				}
				cache[ref.Key()] = value
			}
			info.Resolved = true
			result.refs = append(result.refs, info)
			values = append(values, value.Value)
			node.Value = value.Value
			node.Tag = "!!str"
			node.Style = yaml.DoubleQuotedStyle
			changed = true
		}
		return nil
	}
	if err := walk(root, "", false); err != nil {
		return yamlResolutionResult{}, nil, false, err
	}
	return result, values, changed, nil
}

func uniqueNonEmpty(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// SecretValues 返回需要从日志/错误/管理面脱敏的敏感值副本（不含引用文本本身）。
func (c *Config) SecretValues() []string {
	if c == nil {
		return nil
	}
	if c.secretMeta != nil && len(c.secretMeta.values) > 0 {
		return append([]string(nil), c.secretMeta.values...)
	}
	values := CollectConfigSecrets(c)
	if c.Secrets.Providers.Vault.Token != "" {
		values = append(values, c.Secrets.Providers.Vault.Token)
	}
	for _, key := range c.Secrets.Encryption.Keys {
		if key.Key != "" {
			values = append(values, key.Key)
		}
	}
	return uniqueNonEmpty(values)
}

// SecretRefs 返回配置中密钥引用的只读元数据。
func (c *Config) SecretRefs() []SecretRefInfo {
	if c == nil || c.secretMeta == nil {
		return nil
	}
	return append([]SecretRefInfo(nil), c.secretMeta.refs...)
}

func (c *Config) effectiveActiveKeyID() string {
	if c == nil {
		return ""
	}
	if id := strings.TrimSpace(c.Secrets.Encryption.ActiveKeyID); id != "" {
		return id
	}
	if len(c.Secrets.Encryption.Keys) == 1 {
		return strings.TrimSpace(c.Secrets.Encryption.Keys[0].ID)
	}
	return ""
}

func (c *Config) pendingSecretPath(path string) bool {
	if c == nil || c.secretMeta == nil {
		return false
	}
	for _, ref := range c.secretMeta.refs {
		if ref.Path == path && ref.Pending {
			return true
		}
	}
	return false
}

// validateSecrets 校验 provider/加密配置（在引用解析后运行）。
func (c *Config) validateSecrets(offline bool) error {
	if err := c.Secrets.ValidateProviders(); err != nil {
		return fmt.Errorf("config: secrets: %w", err)
	}
	enc := c.Secrets.Encryption
	if !enc.Enabled && len(enc.Keys) == 0 && strings.TrimSpace(enc.ActiveKeyID) == "" {
		return nil
	}
	if enc.Enabled && len(enc.Keys) == 0 {
		return errors.New("config: secrets.encryption.enabled requires at least one encryption key")
	}
	seen := make(map[string]struct{}, len(enc.Keys))
	ids := make([]string, 0, len(enc.Keys))
	pendingKey := false
	for i, key := range enc.Keys {
		id := strings.TrimSpace(key.ID)
		if id == "" {
			return fmt.Errorf("config: secrets.encryption.keys[%d]: id is required", i)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("config: secrets.encryption.keys[%d]: duplicate key id %q", i, id)
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
		path := fmt.Sprintf("secrets.encryption.keys[%d].key", i)
		material := strings.TrimSpace(key.Key)
		if material == "" {
			return fmt.Errorf("config: %s: key is required", path)
		}
		if secret.IsRefCandidate(material) {
			if offline && c.pendingSecretPath(path) {
				if _, err := secret.ParseRef(material); err == nil {
					pendingKey = true
					continue
				}
			}
			return fmt.Errorf("config: %s: secret reference was not resolved", path)
		}
		if _, err := envelope.DecodeKey(material); err != nil {
			return fmt.Errorf("config: %s: %w", path, err)
		}
	}
	if enc.Enabled {
		active := c.effectiveActiveKeyID()
		if active == "" {
			return errors.New("config: secrets.encryption.active_key_id is required")
		}
		if _, ok := seen[active]; !ok {
			return fmt.Errorf("config: secrets.encryption.active_key_id %q is not present in keys", active)
		}
	}
	_ = ids
	_ = pendingKey
	return nil
}

// EncryptionEnabled 报告是否启用了信封加密。
func (c *Config) EncryptionEnabled() bool {
	return c != nil && c.Secrets.Encryption.Enabled
}

// EncryptionKeyring 根据配置构造 Keyring；未启用返回 (nil, nil)。
func (c *Config) EncryptionKeyring() (*envelope.Keyring, error) {
	if c == nil || !c.Secrets.Encryption.Enabled {
		return nil, nil
	}
	enc := c.Secrets.Encryption
	keys := make([]envelope.Key, 0, len(enc.Keys))
	for i, key := range enc.Keys {
		material := strings.TrimSpace(key.Key)
		if secret.IsRefCandidate(material) {
			return nil, fmt.Errorf("config: secrets.encryption.keys[%d].key: unresolved secret reference", i)
		}
		decoded, err := envelope.DecodeKey(material)
		if err != nil {
			return nil, fmt.Errorf("config: secrets.encryption.keys[%d]: %w", i, err)
		}
		keys = append(keys, envelope.Key{ID: strings.TrimSpace(key.ID), Material: decoded})
	}
	ring, err := envelope.NewKeyring(c.effectiveActiveKeyID(), keys...)
	if err != nil {
		return nil, fmt.Errorf("config: secrets.encryption: %w", err)
	}
	return ring, nil
}

// EncryptsState 报告是否应对状态存储启用信封加密。
func (c *Config) EncryptsState() bool {
	return c != nil && c.Secrets.Encryption.Enabled && c.Secrets.Encryption.EncryptsState()
}

// EncryptsAudit 报告是否应对审计记录启用信封加密。
func (c *Config) EncryptsAudit() bool {
	return c != nil && c.Secrets.Encryption.Enabled && c.Secrets.Encryption.EncryptsAudit()
}

// EncryptsBackups 报告是否应对备份记录启用信封加密。
func (c *Config) EncryptsBackups() bool {
	return c != nil && c.Secrets.Encryption.Enabled && c.Secrets.Encryption.EncryptsBackups()
}
