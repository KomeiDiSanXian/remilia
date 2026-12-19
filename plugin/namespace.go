package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// ErrStateNamespaceForbidden 表示插件访问了未声明/保留/其它插件拥有的 state namespace。
var ErrStateNamespaceForbidden = errors.New("plugin: state namespace forbidden")

// StateNamespaceDeclaration 描述一个插件拥有的 state namespace。
type StateNamespaceDeclaration struct {
	Plugin      string `json:"plugin"`
	Namespace   string `json:"namespace"`
	Rebuildable bool   `json:"rebuildable,omitempty"`
}

// ReservedCoreStateNamespaces 返回框架核心保留的 namespace/前缀（每次返回新切片）。
//
// 核心/框架代码直接使用这些 namespace（例如 fsm、scheduler、connector:<name>）；
// 插件 Manifest 不得声明，插件 Context.State 也不得访问。
func ReservedCoreStateNamespaces() []string {
	return []string{
		"fsm", "fsm-end", "scheduler", "state",
		"cache", "rebuildable",
		"plugin", "wasm", "connector", "identity",
	}
}

// IsReservedCoreStateNamespace 报告 namespace 或其前缀是否属于框架核心保留。
func IsReservedCoreStateNamespace(namespace string) bool {
	namespace = strings.TrimSpace(namespace)
	for _, reserved := range ReservedCoreStateNamespaces() {
		if namespace == reserved || strings.HasPrefix(namespace, reserved+"/") || strings.HasPrefix(namespace, reserved+":") {
			return true
		}
	}
	return false
}

// ValidateStateNamespace 校验插件声明的 namespace 语法。
func ValidateStateNamespace(namespace string) error {
	if namespace == "" {
		return errors.New("state namespace is required")
	}
	if len(namespace) > 64 {
		return fmt.Errorf("state namespace %q exceeds 64 bytes", namespace)
	}
	if IsReservedCoreStateNamespace(namespace) {
		return fmt.Errorf("state namespace %q is reserved for core framework state", namespace)
	}
	for i, r := range namespace {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if i == 0 && (r < 'a' || r > 'z') {
			valid = false
		}
		if !valid {
			return fmt.Errorf("state namespace %q must match ^[a-z][a-z0-9._-]{0,63}$", namespace)
		}
	}
	return nil
}

// BuiltinStateNamespaces 返回内置插件声明的 state namespace 清单（新切片）。
func BuiltinStateNamespaces() []StateNamespaceDeclaration {
	return []StateNamespaceDeclaration{
		{Plugin: "ai", Namespace: "ai.session"},
		{Plugin: "ai", Namespace: "ai.policy"},
		{Plugin: "ai", Namespace: "ai.budget"},
		{Plugin: "ai", Namespace: "ai.kb"},
		{Plugin: "acl", Namespace: "acl"},
		{Plugin: "antispam", Namespace: "antispam"},
		{Plugin: "autoresponder", Namespace: "autoresponder"},
		{Plugin: "broadcast", Namespace: "broadcast"},
		{Plugin: "customcommands", Namespace: "customcommands"},
		{Plugin: "i18n", Namespace: "i18n"},
		{Plugin: "interactions", Namespace: "interaction"},
		{Plugin: "jobs", Namespace: "jobs"},
		{Plugin: "keywordfilter", Namespace: "keywordfilter"},
		{Plugin: "moderation", Namespace: "moderation"},
		{Plugin: "permission", Namespace: "permission"},
		{Plugin: "pluginctrl", Namespace: "pluginctrl"},
		{Plugin: "ratelimit", Namespace: "ratelimit"},
		{Plugin: "remind", Namespace: "remind"},
		{Plugin: "stats", Namespace: "stats"},
		{Plugin: "subscription", Namespace: "subscription"},
		{Plugin: "updater", Namespace: "updater"},
		{Plugin: "verifycode", Namespace: "verifycode"},
		{Plugin: "welcome", Namespace: "welcome"},
		{Plugin: "workflow", Namespace: "workflow"},
		{Plugin: "workflow", Namespace: "workflow-dedup"},
	}
}

// BuiltinStateNamespaceInfo 返回内置 namespace 声明（含 rebuildable）。
func BuiltinStateNamespaceInfo(namespace string) (StateNamespaceDeclaration, bool) {
	namespace = strings.TrimSpace(namespace)
	for _, decl := range BuiltinStateNamespaces() {
		if namespace == decl.Namespace || strings.HasPrefix(namespace, decl.Namespace+"/") {
			return decl, true
		}
	}
	return StateNamespaceDeclaration{}, false
}

// BuiltinStateNamespaceOwner 返回内置 namespace 的拥有者插件名。
func BuiltinStateNamespaceOwner(namespace string) (string, bool) {
	decl, ok := BuiltinStateNamespaceInfo(namespace)
	if !ok {
		return "", false
	}
	return decl.Plugin, true
}

// ValidateStateNamespaceDeclarations 校验一个 Manifest 的 state namespace 声明。
func ValidateStateNamespaceDeclarations(m Manifest) error {
	seen := make(map[string]bool, len(m.StateNamespaces)+len(m.RebuildableStateNamespaces))
	check := func(namespace string, rebuildable bool) error {
		if err := ValidateStateNamespace(namespace); err != nil {
			return err
		}
		if seen[namespace] {
			return fmt.Errorf("duplicate state namespace %q", namespace)
		}
		seen[namespace] = true
		if owner, ok := BuiltinStateNamespaceOwner(namespace); ok {
			if owner != m.Name || m.Source != SourceBuiltin {
				if owner != m.Name {
					return fmt.Errorf("state namespace %q is reserved for builtin plugin %q", namespace, owner)
				}
				return fmt.Errorf("state namespace %q is reserved for builtin source plugins", namespace)
			}
		}
		_ = rebuildable
		return nil
	}
	for _, namespace := range m.StateNamespaces {
		if err := check(namespace, false); err != nil {
			return err
		}
	}
	for _, namespace := range m.RebuildableStateNamespaces {
		if err := check(namespace, true); err != nil {
			return err
		}
	}
	return nil
}

// declaredStateNamespaces 返回插件声明的 namespace 集合（含 rebuildable）。
func (m Manifest) declaredStateNamespaces() map[string]bool {
	if len(m.StateNamespaces) == 0 && len(m.RebuildableStateNamespaces) == 0 {
		return nil
	}
	out := make(map[string]bool, len(m.StateNamespaces)+len(m.RebuildableStateNamespaces))
	for _, ns := range m.StateNamespaces {
		out[ns] = false
	}
	for _, ns := range m.RebuildableStateNamespaces {
		out[ns] = true
	}
	return out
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
		if declared := manifest.declaredStateNamespaces(); len(declared) > 0 {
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
	case stateNamespaceDeclared:
		for owned := range s.owned {
			if namespace == owned || strings.HasPrefix(namespace, owned+"/") {
				return namespace, nil
			}
		}
		if IsReservedCoreStateNamespace(namespace) {
			return deny("core framework namespace")
		}
		if owner, ok := s.owners(namespace); ok && owner != s.plugin {
			return deny("owned by plugin " + owner)
		}
		return deny("namespace is not declared by plugin")
	default:
		if IsReservedCoreStateNamespace(namespace) {
			return deny("core framework namespace")
		}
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
	}
	return s.base.CAS(ctx, mapped, key, old, new)
}

func (s *ownedStateStore) Delete(ctx context.Context, namespace, key string) error {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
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
	}
	return s.base.(state.TTLCAS).CASWithTTL(ctx, mapped, key, old, new, ttl)
}

type ownedDelete struct{ *ownedStateStore }

func (s *ownedDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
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
	}
	return s.base.(state.TTLCAS).CASWithTTL(ctx, mapped, key, old, new, ttl)
}

func (s *ownedTTLDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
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
