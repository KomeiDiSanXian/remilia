package redisstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// InspectInfo 是 Redis 状态键空间的只读统计（不读取值内容）。
type InspectInfo struct {
	Exists      bool `json:"exists"`
	Keys        int  `json:"keys"`
	Namespaces  int  `json:"namespaces"`
	InvalidKeys int  `json:"invalid_keys"`
}

// Inspect 只读 SCAN 指定 namespace 前缀下的键，统计 key/namespace 与无法解析的
// 旧键布局数量；不会读取值，也不修改任何键。prefix 为空表示整个 store 前缀。
func (s *Store) Inspect(ctx context.Context, namespacePrefix string) (InspectInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.client == nil {
		return InspectInfo{}, errors.New("redisstore: store is nil")
	}
	pattern := escapeGlob(s.prefix+encodeNamespace(strings.TrimSuffix(namespacePrefix, "/"))) + "*"
	if namespacePrefix == "" {
		pattern = escapeGlob(s.prefix) + "*"
	}
	seenKey := make(map[string]struct{})
	namespaces := make(map[string]struct{})
	info := InspectInfo{}
	var cursor uint64
	for {
		batch, next, err := s.client.Scan(ctx, cursor, pattern, 128).Result()
		if err != nil {
			return info, fmt.Errorf("redisstore: inspect scan: %w", err)
		}
		for _, fullKey := range batch {
			if _, dup := seenKey[fullKey]; dup {
				continue
			}
			seenKey[fullKey] = struct{}{}
			rest, ok := strings.CutPrefix(fullKey, s.prefix)
			if !ok {
				info.InvalidKeys++
				continue
			}
			sep := strings.IndexByte(rest, ':')
			if sep <= 0 || sep == len(rest)-1 {
				info.InvalidKeys++
				continue
			}
			ns, ok := decodeNamespace(rest[:sep])
			if !ok || state.ValidateNamespace(ns) != nil {
				info.InvalidKeys++
				continue
			}
			namespaces[ns] = struct{}{}
			info.Keys++
		}
		if next == 0 {
			break
		}
		cursor = next
	}
	info.Exists = info.Keys > 0 || info.InvalidKeys > 0
	info.Namespaces = len(namespaces)
	return info, nil
}
