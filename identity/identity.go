// Package identity 定义 v2 的账号、租户、实例标识以及跨平台身份图。
//
// 账号级标识（AccountRef/InstanceID）用于 spool、lease、state、metrics；
// 跨平台主体（User/Link/Graph）是 opt-in 的租户级视图（#234），不改变默认的
// 账号 + 平台 UID 语义。
package identity

import (
	"errors"
	"fmt"
	"strings"
)

// AccountRef 是一个账号的全局唯一标识。
//
// Key 使用 tenant/platform/account 三段拼接；三段都不允许包含 '/' 或 NUL，
// 这样 spool、lease、state、metrics 可以用同一个可读键。
type AccountRef struct {
	Tenant   string `json:"tenant"`
	Platform string `json:"platform"`
	Account  string `json:"account"`
}

// ErrInvalidAccountRef 表示账号标识缺字段或包含非法字符。
var ErrInvalidAccountRef = errors.New("identity: invalid account ref")

// Validate 校验三段均非空且不包含 '/' 或 NUL。
func (a AccountRef) Validate() error {
	for name, value := range map[string]string{
		"tenant":   a.Tenant,
		"platform": a.Platform,
		"account":  a.Account,
	} {
		if value == "" {
			return fmt.Errorf("%w: %s is empty", ErrInvalidAccountRef, name)
		}
		if strings.ContainsAny(value, "/\x00") {
			return fmt.Errorf("%w: %s contains '/' or NUL", ErrInvalidAccountRef, name)
		}
	}
	return nil
}

// Key 返回可读的全局键；调用前应 Validate。
func (a AccountRef) Key() string {
	return a.Tenant + "/" + a.Platform + "/" + a.Account
}

// ParseKey 解析 tenant/platform/account 形式的账号键（#236）。
func ParseKey(key string) (AccountRef, error) {
	parts := strings.Split(key, "/")
	if len(parts) != 3 {
		return AccountRef{}, fmt.Errorf("%w: %q must be tenant/platform/account", ErrInvalidAccountRef, key)
	}
	ref := AccountRef{Tenant: parts[0], Platform: parts[1], Account: parts[2]}
	if err := ref.Validate(); err != nil {
		return AccountRef{}, err
	}
	return ref, nil
}

// InstanceID 是进程实例标识，用于 lease owner、指标和日志。
type InstanceID string

// Validate 校验实例标识非空。
func (id InstanceID) Validate() error {
	if strings.TrimSpace(string(id)) == "" {
		return errors.New("identity: instance id is empty")
	}
	return nil
}
