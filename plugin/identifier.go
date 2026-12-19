package plugin

import (
	"errors"
	"fmt"
	"strings"
)

// MaxPluginNameLength 是插件标识符允许的最大字节长度。
const MaxPluginNameLength = 100

// ValidateIdentifier 校验共享的插件标识符（#609）：非空、长度有界，只允许
// ASCII 字母/数字与 `_`、`.`、`-`，必须以字母或数字开头，且不得包含 `..`。
// 该规则同时用于插件 Manifest、external_plugins 配置、插件注册表、包管理器
// 与脚手架，避免 `/`、`\`、`:`、路径穿越或控制字符造成前缀/命名空间歧义。
func ValidateIdentifier(name string) error {
	if name == "" {
		return errors.New("name is required")
	}
	if len(name) > MaxPluginNameLength {
		return fmt.Errorf("name %q exceeds %d characters", name, MaxPluginNameLength)
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			continue
		}
		return fmt.Errorf("name %q contains invalid character %q (allowed: ASCII letters, digits, '_', '.', '-')", name, r)
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("name %q must not contain \"..\"", name)
	}
	first := name[0]
	if (first < 'a' || first > 'z') && (first < 'A' || first > 'Z') && (first < '0' || first > '9') {
		return fmt.Errorf("name %q must start with an ASCII letter or digit", name)
	}
	return nil
}

// ValidatePluginName 校验插件名：在 ValidateIdentifier 基础上拒绝保留配置键
// `trust` 与 `registry`（它们属于 plugins.* 的配置段，不是插件名）。
func ValidatePluginName(name string) error {
	if err := ValidateIdentifier(name); err != nil {
		return err
	}
	if name == "trust" || name == "registry" {
		return fmt.Errorf("name %q is reserved for plugins.%s", name, name)
	}
	return nil
}
