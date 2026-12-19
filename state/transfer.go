package state

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

var (
	// ErrUnsupportedOperation 表示当前 Store 实现不支持可选的备份/迁移扩展。
	ErrUnsupportedOperation = errors.New("state: operation not supported by store")
	// ErrUnsupportedKey 表示后端中存在无法映射到 namespace/key 模型的原始键，
	// 备份/迁移必须显式报告而不是静默丢弃。
	ErrUnsupportedKey = errors.New("state: unsupported key layout")
)

// UnsupportedKeyError 描述后端里无法映射的原始键。
type UnsupportedKeyError struct {
	Key string
}

func (e *UnsupportedKeyError) Error() string {
	return fmt.Sprintf("%v: %q", ErrUnsupportedKey, e.Key)
}

// Unwrap 让调用方可以用 errors.Is 判断 ErrUnsupportedKey。
func (e *UnsupportedKeyError) Unwrap() error { return ErrUnsupportedKey }

// Entry 是带绝对过期时间的原始状态记录，用于备份与跨后端迁移。
//
// 零值 ExpiresAt 表示永不过期；非零值统一为 UTC。
type Entry struct {
	Namespace string     `json:"namespace"`
	Key       string     `json:"key"`
	Value     []byte     `json:"value"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Clone 返回 Entry 的深拷贝，避免共享底层切片/时间指针。
func (e Entry) Clone() Entry {
	out := Entry{
		Namespace: e.Namespace,
		Key:       e.Key,
		Value:     CloneValue(e.Value),
	}
	if e.ExpiresAt != nil {
		t := e.ExpiresAt.UTC()
		out.ExpiresAt = &t
	}
	return out
}

// Expired 报告记录在 now 时刻是否已过期。
func (e Entry) Expired(now time.Time) bool {
	return e.ExpiresAt != nil && !now.Before(*e.ExpiresAt)
}

// Exporter 是 Store 的可选扩展：枚举 namespace 与带过期时间的记录，
// 供备份、校验与跨后端迁移使用（#428）。
//
// ExportNamespace 必须按 key 字节序升序返回该 namespace 内仍然存活的记录；
// 值按 CloneValue 规范化。ListNamespaces 返回排序后的所有含存活记录的 namespace。
type Exporter interface {
	ListNamespaces(ctx context.Context) ([]string, error)
	ExportNamespace(ctx context.Context, namespace string) ([]Entry, error)
}

// Replacer 是 Store 的可选扩展：原子替换某个 namespace 前缀范围内的全部记录。
//
// prefix 为空表示替换整个 store；非空时只替换 namespace 以 prefix 开头的记录，
// 其它 namespace 必须原样保留。实现必须保证失败/中断不会暴露半成品目标：
// 文件后端使用 staging + journal + 原子改名，SQLite 使用单事务，Redis 使用
// MULTI/EXEC 事务，内存后端在锁内整体替换。过期记录（ExpiresAt <= now）不会写入。
type Replacer interface {
	ReplaceScope(ctx context.Context, prefix string, entries []Entry) error
}

// SnapshotAll 读取 Store 中的全部存活记录（按 namespace/key 升序）。
func SnapshotAll(ctx context.Context, store Store) ([]Entry, error) {
	return SnapshotFiltered(ctx, store, "")
}

// SnapshotFiltered 读取 namespace 以 namespacePrefix 开头的全部存活记录。
func SnapshotFiltered(ctx context.Context, store Store, namespacePrefix string) ([]Entry, error) {
	if store == nil {
		return nil, errors.New("state: snapshot requires a store")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	exp, ok := store.(Exporter)
	if !ok {
		return nil, fmt.Errorf("%w: %T does not implement state.Exporter", ErrUnsupportedOperation, store)
	}
	namespaces, err := exp.ListNamespaces(ctx)
	if err != nil {
		return nil, err
	}
	sort.Strings(namespaces)
	var out []Entry
	seenNS := make(map[string]struct{}, len(namespaces))
	for _, ns := range namespaces {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if namespacePrefix != "" && !strings.HasPrefix(ns, namespacePrefix) {
			continue
		}
		if _, dup := seenNS[ns]; dup {
			continue
		}
		seenNS[ns] = struct{}{}
		items, err := exp.ExportNamespace(ctx, ns)
		if err != nil {
			return nil, fmt.Errorf("state: export namespace %q: %w", ns, err)
		}
		for _, item := range items {
			if err := ValidateKey(item.Namespace, item.Key); err != nil {
				return nil, fmt.Errorf("state: invalid exported entry in namespace %q: %w", ns, err)
			}
			if item.Namespace != ns {
				return nil, fmt.Errorf("state: exporter returned namespace %q while exporting %q", item.Namespace, ns)
			}
			out = append(out, item.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

// ValidateEntries 校验替换批次的 namespace/key 与 scope 前缀，返回去重后的副本。
func ValidateEntries(prefix string, entries []Entry) ([]Entry, error) {
	seen := make(map[string]struct{}, len(entries))
	out := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		if err := ValidateKey(entry.Namespace, entry.Key); err != nil {
			return nil, err
		}
		if prefix != "" && !strings.HasPrefix(entry.Namespace, prefix) {
			return nil, fmt.Errorf("state: entry namespace %q is outside replacement scope %q", entry.Namespace, prefix)
		}
		id := entry.Namespace + "\x00" + entry.Key
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("state: duplicate entry %s/%s in replacement batch", entry.Namespace, entry.Key)
		}
		seen[id] = struct{}{}
		out = append(out, entry.Clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}
