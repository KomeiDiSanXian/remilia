package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// ErrStateNamespaceForbidden 表示插件访问了未声明/保留/其它插件拥有的 state namespace。
var ErrStateNamespaceForbidden = errors.New("plugin: state namespace forbidden")

// StateNamespaceDeclaration 描述一个插件拥有的 state namespace（#650）。
type StateNamespaceDeclaration = core.StateNamespaceDeclaration

// ReservedCoreStateNamespaces 返回框架核心保留的 namespace/前缀（每次返回新切片）。
func ReservedCoreStateNamespaces() []string { return core.ReservedCoreStateNamespaces() }

// IsReservedCoreStateNamespace 报告 namespace 或其前缀是否属于框架核心保留。
func IsReservedCoreStateNamespace(namespace string) bool {
	return core.IsReservedCoreStateNamespace(namespace)
}

// ValidateStateNamespace 校验插件声明的 namespace 语法。
func ValidateStateNamespace(namespace string) error { return core.ValidateStateNamespace(namespace) }

// BuiltinStateNamespaces 返回内置插件声明的 state namespace 清单（新切片）。
func BuiltinStateNamespaces() []StateNamespaceDeclaration { return core.BuiltinStateNamespaces() }

// BuiltinStateNamespaceInfo 返回内置 namespace 声明（含 rebuildable）。
func BuiltinStateNamespaceInfo(namespace string) (StateNamespaceDeclaration, bool) {
	return core.BuiltinStateNamespaceInfo(namespace)
}

// BuiltinStateNamespaceOwner 返回内置 namespace 的拥有者插件名。
func BuiltinStateNamespaceOwner(namespace string) (string, bool) {
	return core.BuiltinStateNamespaceOwner(namespace)
}

// ValidateStateNamespaceDeclarations 校验一个 Manifest 的 state namespace 声明。
func ValidateStateNamespaceDeclarations(m Manifest) error {
	return core.ValidateStateNamespaceDeclarations(m)
}

// declaredStateNamespaces 返回插件声明的 namespace 集合（含 rebuildable）。
func declaredStateNamespaces(m Manifest) map[string]bool {
	return core.DeclaredStateNamespaces(m)
}

// StateNamespaceOwner 查询注册表中 namespace 的拥有者插件。
func (r *Registry) StateNamespaceOwner(namespace string) (string, bool) {
	if r == nil {
		return "", false
	}
	namespace = strings.TrimSpace(namespace)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.stateOwners != nil {
		if owner, ok := r.stateOwners[namespace]; ok {
			return owner, true
		}
		// 子命名空间沿用父声明所有权。
		for declared, owner := range r.stateOwners {
			if strings.HasPrefix(namespace, declared+"/") {
				return owner, true
			}
		}
	}
	return "", false
}

type stateNamespaceMode int

const (
	stateNamespaceDeclared stateNamespaceMode = iota
	stateNamespaceScoped
	stateNamespaceWASM
)

// pluginStateStore 返回当前插件的受限 state.Store 视图。
func (h *Host) pluginStateStore(name string) state.Store {
	base := h.cfg.State
	if base == nil {
		return nil
	}
	manifest, _ := h.cfg.Registry.Manifest(name)
	mode := stateNamespaceScoped
	owned := map[string]bool{}
	wasmPrefix := ""
	switch manifest.Source {
	case SourceWASM:
		mode = stateNamespaceWASM
		if h.cfg.Account != nil {
			wasmPrefix = "wasm/" + h.cfg.Account.Key() + "/" + name
		} else {
			wasmPrefix = "wasm/" + name
		}
	default:
		if declared := declaredStateNamespaces(manifest); len(declared) > 0 {
			mode = stateNamespaceDeclared
			owned = declared
		}
	}
	owners := func(namespace string) (string, bool) {
		// 先看静态内置声明（即使内置插件尚未注册也不可占用/读取），
		// 再看注册表声明（第三方插件之间互斥）。
		if owner, ok := BuiltinStateNamespaceOwner(namespace); ok {
			return owner, true
		}
		if owner, ok := h.cfg.Registry.StateNamespaceOwner(namespace); ok {
			return owner, true
		}
		return "", false
	}
	audit := func(namespace string, cause error) {
		if h.cfg.Logger != nil {
			h.cfg.Logger.Warn("plugin: state namespace denied",
				"plugin", name, "namespace", namespace, "error", cause)
		}
		h.Audit(AuditRecord{
			Action:  "plugin.state.denied",
			Content: fmt.Sprintf("plugin %q denied state namespace %q", name, namespace),
			Meta:    map[string]any{"plugin": name, "namespace": namespace, "error": cause.Error()},
		})
	}
	store := &ownedStateStore{
		base: base, plugin: name, mode: mode, owned: owned,
		wasmPrefix: wasmPrefix, owners: owners, audit: audit,
		schemaVersion: manifest.StateSchemaVersion,
	}
	if h.cfg.Registry != nil {
		store.migrate = h.cfg.Registry.stateMigration(name)
	}
	_, ttl := base.(state.TTLCAS)
	_, condDelete := base.(state.CondDelete)
	switch {
	case ttl && condDelete:
		return &ownedTTLDelete{ownedStateStore: store}
	case ttl:
		return &ownedTTL{ownedStateStore: store}
	case condDelete:
		return &ownedDelete{ownedStateStore: store}
	default:
		return store
	}
}

type ownedStateStore struct {
	base       state.Store
	plugin     string
	mode       stateNamespaceMode
	owned      map[string]bool
	wasmPrefix string
	owners     func(string) (string, bool)
	audit      func(string, error)
	// schemaVersion 是 Manifest.StateSchemaVersion；>0 时启用版本化状态契约（#649）。
	schemaVersion int
	migrate       StateMigrateFunc
}

func (s *ownedStateStore) mapNamespace(namespace string) (string, error) {
	if namespace == "" {
		return namespace, state.ValidateNamespace(namespace)
	}
	deny := func(reason string) (string, error) {
		err := fmt.Errorf("%w: plugin %q namespace %q: %s", ErrStateNamespaceForbidden, s.plugin, namespace, reason)
		if s.audit != nil {
			s.audit(namespace, err)
		}
		return "", err
	}
	switch s.mode {
	case stateNamespaceWASM:
		if namespace == s.wasmPrefix || strings.HasPrefix(namespace, s.wasmPrefix+"/") {
			return namespace, nil
		}
		return deny("outside wasm plugin scope")
	default:
		// #559/#650：interaction 是框架共享交互状态空间（Router token / AI 审批），
		// 保持与 interactions 插件同一底层 namespace 以支持跨重启恢复。
		if core.IsSharedFrameworkStateNamespace(namespace) {
			return namespace, nil
		}
	}
	// 核心保留 namespace（含 qos）必须优先于声明列表检查：即使声明校验被绕过，
	// 已声明该 namespace 的插件也不得访问核心状态（#673 纵深防御）。
	if IsReservedCoreStateNamespace(namespace) {
		return deny("core framework namespace")
	}
	switch s.mode {
	case stateNamespaceDeclared:
		for owned := range s.owned {
			if namespace == owned || strings.HasPrefix(namespace, owned+"/") {
				return namespace, nil
			}
		}
		if owner, ok := s.owners(namespace); ok && owner != s.plugin {
			return deny("owned by plugin " + owner)
		}
		return deny("namespace is not declared by plugin")
	default:
		if owner, ok := s.owners(namespace); ok && owner != s.plugin {
			return deny("owned by plugin " + owner)
		}
		return "plugin/" + s.plugin + "/" + namespace, nil
	}
}

func (s *ownedStateStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return nil, err
	}
	raw, err := s.base.Get(ctx, mapped, key)
	if err != nil {
		return nil, err
	}
	return s.hydrate(ctx, namespace, mapped, key, raw)
}

func (s *ownedStateStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return err
	}
	if s.schemaVersion > 0 {
		if err := validatePluginWriteSchema(value, s.schemaVersion); err != nil {
			return err
		}
		// 写前读取并拒绝覆盖未来/损坏版本记录（#674）。state.Store 没有带条件的
		// Put；对 CAS/CASWithTTL/DeleteIf 使用后端条件操作关闭并发窗口，Put 的
		// 残余窗口见 docs/v2/compatibility.md。
		if _, _, err := s.readExistingForMutation(ctx, mapped, namespace, key); err != nil {
			return err
		}
	}
	return s.base.Put(ctx, mapped, key, value, opts...)
}

func (s *ownedStateStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	if s.schemaVersion > 0 {
		if err := validatePluginWriteSchema(new, s.schemaVersion); err != nil {
			return false, err
		}
		if err := s.guardOldValueSchema(old, mapped, namespace, key); err != nil {
			return false, err
		}
		if _, _, err := s.readExistingForMutation(ctx, mapped, namespace, key); err != nil {
			return false, err
		}
	}
	return s.base.CAS(ctx, mapped, key, old, new)
}

func (s *ownedStateStore) Delete(ctx context.Context, namespace, key string) error {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return err
	}
	if s.schemaVersion <= 0 {
		return s.base.Delete(ctx, mapped, key)
	}
	// 优先使用后端原子条件删除（CondDelete）循环重读并重新校验，关闭
	// read-then-delete 的 TOCTOU 窗口；版本/并发变化时不会误删新写入的未来记录。
	if cond, ok := s.base.(state.CondDelete); ok {
		for range maxStateMutationRetries {
			raw, exists, err := s.readExistingForMutation(ctx, mapped, namespace, key)
			if err != nil {
				return err
			}
			if !exists {
				return nil
			}
			deleted, err := cond.DeleteIf(ctx, mapped, key, raw)
			if err != nil {
				return err
			}
			if deleted {
				return nil
			}
		}
		return fmt.Errorf("plugin: delete %s/%s contended for %d attempts", namespace, key, maxStateMutationRetries)
	}
	// 后端未实现 CondDelete 时退化为读取校验后 Delete；残余窗口记录在
	// docs/v2/compatibility.md。
	_, exists, err := s.readExistingForMutation(ctx, mapped, namespace, key)
	if err != nil || !exists {
		return err
	}
	return s.base.Delete(ctx, mapped, key)
}

func (s *ownedStateStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return nil, err
	}
	items, err := s.base.List(ctx, mapped, prefix, limit)
	if err != nil {
		return nil, err
	}
	if s.schemaVersion <= 0 {
		return items, nil
	}
	for i := range items {
		migrated, hydrateErr := s.hydrate(ctx, namespace, mapped, items[i].Key, items[i].Value)
		if hydrateErr != nil {
			return nil, hydrateErr
		}
		items[i].Value = migrated
	}
	return items, nil
}

type ownedTTL struct{ *ownedStateStore }

func (s *ownedTTL) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	if s.schemaVersion > 0 {
		if err := validatePluginWriteSchema(new, s.schemaVersion); err != nil {
			return false, err
		}
		if err := s.guardOldValueSchema(old, mapped, namespace, key); err != nil {
			return false, err
		}
		if _, _, err := s.readExistingForMutation(ctx, mapped, namespace, key); err != nil {
			return false, err
		}
	}
	return s.base.(state.TTLCAS).CASWithTTL(ctx, mapped, key, old, new, ttl)
}

type ownedDelete struct{ *ownedStateStore }

func (s *ownedDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	if s.schemaVersion > 0 {
		if err := s.guardOldValueSchema(old, mapped, namespace, key); err != nil {
			return false, err
		}
		if _, _, err := s.readExistingForMutation(ctx, mapped, namespace, key); err != nil {
			return false, err
		}
	}
	return s.base.(state.CondDelete).DeleteIf(ctx, mapped, key, old)
}

type ownedTTLDelete struct{ *ownedStateStore }

func (s *ownedTTLDelete) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	if s.schemaVersion > 0 {
		if err := validatePluginWriteSchema(new, s.schemaVersion); err != nil {
			return false, err
		}
		if err := s.guardOldValueSchema(old, mapped, namespace, key); err != nil {
			return false, err
		}
		if _, _, err := s.readExistingForMutation(ctx, mapped, namespace, key); err != nil {
			return false, err
		}
	}
	return s.base.(state.TTLCAS).CASWithTTL(ctx, mapped, key, old, new, ttl)
}

func (s *ownedTTLDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	if s.schemaVersion > 0 {
		if err := s.guardOldValueSchema(old, mapped, namespace, key); err != nil {
			return false, err
		}
		if _, _, err := s.readExistingForMutation(ctx, mapped, namespace, key); err != nil {
			return false, err
		}
	}
	return s.base.(state.CondDelete).DeleteIf(ctx, mapped, key, old)
}

var (
	_ state.Store      = (*ownedStateStore)(nil)
	_ state.TTLCAS     = (*ownedTTL)(nil)
	_ state.CondDelete = (*ownedDelete)(nil)
	_ state.TTLCAS     = (*ownedTTLDelete)(nil)
	_ state.CondDelete = (*ownedTTLDelete)(nil)
)
