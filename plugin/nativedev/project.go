// Package nativedev 提供 Native Go 插件的本地开发 Runner（#820）。
//
// Runner 通过生成临时独立 Go module、编译并启动子进程来装载 Native 插件，
// 不使用 Go 标准库 plugin 动态加载。它只模拟平台边界（本地账号与事件注入），
// 组合真实的 plugin.Registry/Host、engine.Engine 与文件状态存储。
package nativedev

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Project 是已解析的 Native 插件项目元数据。
type Project struct {
	Dir        string
	Name       string
	Module     string
	ConfigPath string
	Manifest   plugin.Manifest
	Schema     []plugin.ConfigField
	// Config 是最近一次成功加载的原始插件配置 map（plugins.<name> 片段或直接 map）。
	Config map[string]any
}

type projectDescriptor struct {
	Schema int    `yaml:"schema"`
	Name   string `yaml:"name"`
	Type   string `yaml:"type"`
}

// LoadProject 读取 Native 插件项目的 plugin.yaml、go.mod 与默认配置。
func LoadProject(dir string) (*Project, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("nativedev: project directory is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("nativedev: resolve project directory %s: %w", dir, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("nativedev: project directory %s: %w", abs, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("nativedev: project path %s is not a directory", abs)
	}
	descPath := filepath.Join(abs, "plugin.yaml")
	data, err := os.ReadFile(descPath)
	if err != nil {
		return nil, fmt.Errorf("nativedev: read %s: %w", descPath, err)
	}
	var desc projectDescriptor
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&desc); err != nil {
		return nil, fmt.Errorf("nativedev: parse %s: %w", descPath, err)
	}
	if desc.Schema != 1 {
		return nil, fmt.Errorf("nativedev: %s: unsupported schema %d (want 1)", descPath, desc.Schema)
	}
	if desc.Type != "native" {
		return nil, fmt.Errorf("nativedev: %s: project type %q is not native", descPath, desc.Type)
	}
	if strings.TrimSpace(desc.Name) == "" {
		return nil, fmt.Errorf("nativedev: %s: name is required", descPath)
	}
	if err := plugin.ValidatePluginName(desc.Name); err != nil {
		return nil, fmt.Errorf("nativedev: %s: %w", descPath, err)
	}
	module, err := readModulePath(filepath.Join(abs, "go.mod"))
	if err != nil {
		return nil, err
	}
	configPath := resolveConfigPath(abs, "")
	rawConfig, err := LoadPluginConfig(configPath, desc.Name)
	if err != nil {
		return nil, err
	}
	return &Project{
		Dir:        abs,
		Name:       desc.Name,
		Module:     module,
		ConfigPath: configPath,
		Config:     rawConfig,
	}, nil
}

func readModulePath(goModPath string) (string, error) {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return "", fmt.Errorf("nativedev: read %s: %w", goModPath, err)
	}
	for line := range strings.Lines(string(data)) {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "module "); ok {
			module := strings.TrimSpace(rest)
			if i := strings.Index(module, "//"); i >= 0 {
				module = strings.TrimSpace(module[:i])
			}
			module = strings.Trim(module, `"`)
			if module == "" {
				break
			}
			return module, nil
		}
	}
	return "", fmt.Errorf("nativedev: %s: module path is missing", goModPath)
}

func resolveConfigPath(projectDir, override string) string {
	if strings.TrimSpace(override) != "" {
		path := override
		if !filepath.IsAbs(path) {
			path = filepath.Join(projectDir, path)
		}
		return filepath.Clean(path)
	}
	for _, rel := range []string{"config.yaml", filepath.Join("examples", "config.yaml")} {
		path := filepath.Join(projectDir, rel)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return ""
}

// LoadPluginConfig 读取 YAML 配置；当文件包含顶层 plugins.<name> 时提取该片段，
// 否则把文件视为插件自身的配置 map。文件不存在返回空 map。
func LoadPluginConfig(path, pluginName string) (map[string]any, error) {
	if strings.TrimSpace(path) == "" {
		return map[string]any{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("nativedev: read config %s: %w", path, err)
	}
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("nativedev: parse config %s: %w", path, err)
	}
	if raw == nil {
		return map[string]any{}, nil
	}
	if pluginsRaw, ok := raw["plugins"]; ok {
		plugins, ok := pluginsRaw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("nativedev: config %s: plugins must be a mapping", path)
		}
		entry, ok := plugins[pluginName]
		if !ok || entry == nil {
			return map[string]any{}, nil
		}
		cfg, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("nativedev: config %s: plugins.%s must be a mapping", path, pluginName)
		}
		return cloneMap(cfg), nil
	}
	return cloneMap(raw), nil
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(src))
	for key, value := range src {
		out[key] = value
	}
	return out
}
