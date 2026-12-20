package pkgmgr

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
)

// DefaultExternalPluginVersion 是未配置 version 时的 manifest 版本。
const DefaultExternalPluginVersion = "0.0.0"

// ExternalPlugin 是 external_plugins 配置项与包管理器共享的视图。
type ExternalPlugin struct {
	Name         string   `yaml:"name"`
	Path         string   `yaml:"path"`
	Version      string   `yaml:"version"`
	Scope        string   `yaml:"scope"`
	Events       []string `yaml:"events"`
	Capabilities []string `yaml:"capabilities,omitempty"`
	// StateSchemaVersion 是签名 manifest 声明的持久化状态 schema 版本（#649）。
	// 外部 WASM 插件当前仅支持 0；非零在 manifest/材料化阶段被拒绝（#676）。
	StateSchemaVersion int            `yaml:"state_schema_version,omitempty"`
	Extra              map[string]any `yaml:",inline" json:"extra,omitempty"`
}

// Normalize 返回补齐默认值的配置项副本。
func (e ExternalPlugin) Normalize() ExternalPlugin {
	out := e
	out.Name = strings.TrimSpace(out.Name)
	out.Path = strings.TrimSpace(out.Path)
	out.Version = strings.TrimSpace(out.Version)
	if out.Version == "" {
		out.Version = DefaultExternalPluginVersion
	}
	out.Scope = strings.ToLower(strings.TrimSpace(out.Scope))
	if out.Scope == "" {
		out.Scope = string(core.ScopeAccount)
	}
	if len(out.Events) > 0 {
		out.Events = append([]string(nil), out.Events...)
	}
	if len(out.Capabilities) > 0 {
		out.Capabilities = append([]string(nil), out.Capabilities...)
	}
	if len(out.Extra) > 0 {
		out.Extra = make(map[string]any, len(out.Extra))
		maps.Copy(out.Extra, e.Extra)
	}
	return out
}

// RuntimeManifest 按 external_plugins 配置构造运行期 manifest。
//
// 分发版加载器不读取安装目录中的 manifest 副本，而是从 external_plugins
// name/path/version/scope 重建 Manifest；包管理器必须用同一函数计算签名
// 覆盖的 manifest 哈希，确保安装后仍能通过 Registry.Verify。
func RuntimeManifest(e ExternalPlugin) core.Manifest {
	n := e.Normalize()
	// 逐字段赋值而非复合字面量：pluginlint 静态扫描 core.Manifest 字面量，
	// 这里属于运行时构造，不应被当成构建期内置 manifest 校验。
	var m core.Manifest
	m.APIVersion = "v2"
	m.Name = n.Name
	m.Version = n.Version
	m.Scope = core.Scope(n.Scope)
	m.Source = core.SourceWASM
	m.Isolation = core.IsolationSandbox
	m.StateSchemaVersion = n.StateSchemaVersion
	if len(n.Capabilities) > 0 {
		m.Capabilities = make([]core.Capability, len(n.Capabilities))
		for i, capability := range n.Capabilities {
			m.Capabilities[i] = core.Capability(strings.TrimSpace(capability))
		}
	}
	return m
}

func capabilityNames(capabilities []core.Capability) []string {
	if len(capabilities) == 0 {
		return nil
	}
	out := make([]string, len(capabilities))
	for i, capability := range capabilities {
		out[i] = string(capability)
	}
	return out
}

// ManagedArtifactPath 返回活动 .wasm 路径。
func ManagedArtifactPath(installDir, name string) string {
	return joinClean(installDir, name+".wasm")
}

// ManagedManifestPath 返回活动 manifest 副本路径。
func ManagedManifestPath(installDir, name string) string {
	return joinClean(installDir, name+".manifest.json")
}

func joinClean(dir, base string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return base
	}
	return strings.TrimRight(dir, `/\`) + string(os.PathSeparator) + base
}

func rootMapping(doc *yaml.Node) (*yaml.Node, error) {
	if doc == nil || len(doc.Content) == 0 {
		return nil, errors.New("empty YAML document")
	}
	root := doc.Content[0]
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	if root.Kind == 0 {
		root.Kind = yaml.MappingNode
		root.Tag = "!!map"
	}
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("YAML root must be a mapping")
	}
	return root, nil
}

func mappingValue(mapping *yaml.Node, key string) (*yaml.Node, int) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, -1
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		k := mapping.Content[i]
		if k.Kind == yaml.ScalarNode && k.Value == key {
			return mapping.Content[i+1], i + 1
		}
	}
	return nil, -1
}

// parseExternalPlugins 从原始配置 YAML 读取 external_plugins。
func parseExternalPlugins(raw []byte) ([]ExternalPlugin, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode config YAML: %w", err)
	}
	root, err := rootMapping(&doc)
	if err != nil {
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, nil
		}
		return nil, err
	}
	node, _ := mappingValue(root, "external_plugins")
	if node == nil || node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, errors.New("config external_plugins must be a sequence")
	}
	out := make([]ExternalPlugin, 0, len(node.Content))
	for i, item := range node.Content {
		var ep ExternalPlugin
		if err := item.Decode(&ep); err != nil {
			return nil, fmt.Errorf("config external_plugins[%d]: %w", i, err)
		}
		out = append(out, ep)
	}
	return out, nil
}

// editExternalPlugins 原子语义地更新配置中某个外部插件条目：
// entry 非 nil 时新增/替换；nil 时删除该条目。保留配置其余字段与注释。
func editExternalPlugins(raw []byte, name string, entry *ExternalPlugin) ([]byte, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("plugin name is required")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode config YAML: %w", err)
	}
	if len(doc.Content) == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root, err := rootMapping(&doc)
	if err != nil {
		return nil, err
	}
	seq, _ := mappingValue(root, "external_plugins")
	if seq == nil {
		if entry == nil {
			return encodeYAML(&doc)
		}
		key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "external_plugins"}
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content, key, seq)
	}
	if seq.Kind == yaml.ScalarNode && seq.Tag == "!!null" {
		seq.Kind = yaml.SequenceNode
		seq.Tag = "!!seq"
		seq.Value = ""
		seq.Content = nil
	}
	if seq.Kind != yaml.SequenceNode {
		return nil, errors.New("config external_plugins must be a sequence")
	}
	found := -1
	for i, item := range seq.Content {
		var existing ExternalPlugin
		if err := item.Decode(&existing); err != nil {
			return nil, fmt.Errorf("config external_plugins[%d]: %w", i, err)
		}
		if strings.TrimSpace(existing.Name) == name {
			found = i
			break
		}
	}
	switch {
	case entry == nil:
		if found >= 0 {
			seq.Content = append(seq.Content[:found], seq.Content[found+1:]...)
		}
	case found >= 0:
		rendered, nodeErr := externalPluginNode(*entry)
		if nodeErr != nil {
			return nil, nodeErr
		}
		seq.Content[found] = mergeExternalPluginNode(seq.Content[found], rendered)
	default:
		rendered, nodeErr := externalPluginNode(*entry)
		if nodeErr != nil {
			return nil, nodeErr
		}
		seq.Content = append(seq.Content, rendered)
	}
	return encodeYAML(&doc)
}

func externalPluginNode(entry ExternalPlugin) (*yaml.Node, error) {
	n := entry.Normalize()
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	add := func(key, value string) {
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
		)
	}
	add("name", n.Name)
	add("path", n.Path)
	add("version", n.Version)
	add("scope", n.Scope)
	addList := func(key string, values []string) {
		if len(values) == 0 {
			return
		}
		keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
		seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, value := range values {
			seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
		}
		node.Content = append(node.Content, keyNode, seq)
	}
	addList("events", n.Events)
	addList("capabilities", n.Capabilities)
	if n.StateSchemaVersion != 0 {
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "state_schema_version"},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(n.StateSchemaVersion)},
		)
	}
	if len(n.Extra) > 0 {
		keys := make([]string, 0, len(n.Extra))
		for key := range n.Extra {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			valueNode := &yaml.Node{}
			if err := valueNode.Encode(n.Extra[key]); err != nil {
				return nil, fmt.Errorf("config external_plugins[%s]: encode %q: %w", n.Name, key, err)
			}
			node.Content = append(node.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, valueNode)
		}
	}
	return node, nil
}

func mergeExternalPluginNode(existing, rendered *yaml.Node) *yaml.Node {
	if existing == nil || existing.Kind != yaml.MappingNode {
		return rendered
	}
	desired := make(map[string]*yaml.Node, len(rendered.Content)/2)
	for i := 0; i+1 < len(rendered.Content); i += 2 {
		desired[rendered.Content[i].Value] = rendered.Content[i+1]
	}
	out := &yaml.Node{}
	*out = *existing
	out.Content = nil
	seen := make(map[string]bool, len(desired))
	for i := 0; i+1 < len(existing.Content); i += 2 {
		key := existing.Content[i]
		oldValue := existing.Content[i+1]
		if key.Kind != yaml.ScalarNode {
			out.Content = append(out.Content, key, oldValue)
			continue
		}
		name := key.Value
		value, ok := desired[name]
		if !ok {
			if isManagedExternalPluginKey(name) {
				continue
			}
			out.Content = append(out.Content, key, oldValue)
			continue
		}
		value.HeadComment = oldValue.HeadComment
		value.LineComment = oldValue.LineComment
		value.FootComment = oldValue.FootComment
		out.Content = append(out.Content, key, value)
		seen[name] = true
	}
	for i := 0; i+1 < len(rendered.Content); i += 2 {
		name := rendered.Content[i].Value
		if seen[name] {
			continue
		}
		out.Content = append(out.Content, rendered.Content[i], rendered.Content[i+1])
	}
	return out
}

func isManagedExternalPluginKey(key string) bool {
	switch key {
	case "name", "path", "version", "scope", "events", "capabilities", "state_schema_version":
		return true
	default:
		return false
	}
}

func encodeYAML(doc *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode config YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("close config YAML encoder: %w", err)
	}
	data := buf.Bytes()
	if len(data) == 0 || data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	return data, nil
}
