package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// ConfigRevision 返回原始配置文件字节的 SHA-256 十六进制摘要（乐观并发令牌）。
func ConfigRevision(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ConfigSecretRefView 是配置密钥引用元数据的只读视图（不含密钥值）。
type ConfigSecretRefView struct {
	Path     string `json:"path"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	Resolved bool   `json:"resolved"`
	Pending  bool   `json:"pending,omitempty"`
	Local    bool   `json:"local"`
}

// ConfigSecretRefViews 把 Config.SecretRefs() 投影为不含值的元数据列表。
func ConfigSecretRefViews(cfg *Config) []ConfigSecretRefView {
	if cfg == nil {
		return nil
	}
	refs := cfg.SecretRefs()
	if len(refs) == 0 {
		return nil
	}
	out := make([]ConfigSecretRefView, 0, len(refs))
	for _, ref := range refs {
		out = append(out, ConfigSecretRefView(ref))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Version < out[j].Version
	})
	return out
}

// RedactConfigYAML 返回一份脱敏后的 YAML 快照。
//
// 解析失败时返回 error（调用方仍可展示脱敏后的错误/状态，而不猜测配置内容）。
// 所有敏感路径、secret: 引用与调用方/配置解析得到的密钥值都会被替换为
// [redacted]，非敏感结构与字段名保留。
func RedactConfigYAML(raw []byte, extraSecrets ...string) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", errors.New("config is empty")
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var root yaml.Node
	if err := dec.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return "", errors.New("config is empty")
		}
		return "", err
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
		switch node.Kind {
		case yaml.DocumentNode:
			for _, child := range node.Content {
				walk(child, path, sensitive)
			}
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
			if len(path) > 0 && !isConfigSchemaFieldName(path[:len(path)-1], path[len(path)-1]) &&
				IsSensitiveConfigKey(pathString) {
				leafSensitive = true
			}
			if secret.IsRefCandidate(node.Value) {
				leafSensitive = true
			}
			if leafSensitive {
				node.Value = configRedactedValue
				node.Tag = "!!str"
				node.Style = 0
			}
		}
	}
	walk(&root, nil, false)
	encoded, err := yaml.Marshal(&root)
	if err != nil {
		return "", err
	}
	secrets := CollectConfigSecretsFromYAML(raw)
	secrets = append(secrets, extraSecrets...)
	text := RedactSecrets(string(encoded), secrets)
	return text, nil
}

// CollectAllConfigSecrets 合并原始 YAML 与已解析配置中的敏感值，用于错误/审计兜底脱敏。
func CollectAllConfigSecrets(raw []byte, configs ...*Config) []string {
	seen := make(map[string]struct{})
	add := func(values []string) {
		for _, value := range values {
			if value != "" && value != configRedactedValue {
				seen[value] = struct{}{}
			}
		}
	}
	if len(raw) > 0 {
		add(CollectConfigSecretsFromYAML(raw))
	}
	for _, cfg := range configs {
		if cfg == nil {
			continue
		}
		add(cfg.SecretValues())
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// SanitizeConfigChanges 对外暴露差异兜底脱敏（供 cmd/remilia 校验/回滚路径复用）。
func SanitizeConfigChanges(changes []control.ConfigChange, secrets []string) []control.ConfigChange {
	return sanitizeConfigChanges(changes, secrets)
}

// ConfigBackupPath 返回默认备份文件路径。
func ConfigBackupPath(path string) string {
	return strings.TrimSpace(path) + ".bak"
}

// ConfigFailedBackupPath 返回回滚前保存当前（待恢复）配置的路径。
func ConfigFailedBackupPath(path string) string {
	return strings.TrimSpace(path) + ".bad"
}

// ReadConfigBackupRevision 返回备份文件当前摘要；不存在/不可读时返回 false。
func ReadConfigBackupRevision(path string) (string, bool) {
	raw, err := os.ReadFile(ConfigBackupPath(path))
	if err != nil {
		return "", false
	}
	return ConfigRevision(raw), true
}
