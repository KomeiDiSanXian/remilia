package plugintest

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// PluginState 返回映射到指定插件 namespace 归属规则的 state.Store 视图。
//
// 该视图与插件在 Host 中拿到的 Context.State 使用同一套 namespace 映射：
//   - 未声明 StateNamespaces 的原生插件：逻辑 namespace 映射到
//     plugin/<pluginName>/<namespace>；
//   - 声明了 StateNamespaces/RebuildableStateNamespaces 的插件：只能访问其
//     声明拥有的 namespace（或子 namespace）；
//   - 核心保留 namespace（fsm/qos/plugin 等）、其它插件拥有的 namespace 会返回
//     包装 plugin.ErrStateNamespaceForbidden 的错误，不会绕过所有权检查。
//
// 需要绕开插件映射直接检查底层存储时使用 Environment.State()。
func (e *Environment) PluginState(pluginName string) state.Store {
	base := &pluginStateStore{env: e, plugin: pluginName}
	_, ttl := e.state.(state.TTLCAS)
	_, condDelete := e.state.(state.CondDelete)
	switch {
	case ttl && condDelete:
		return &pluginStateTTLDelete{pluginStateStore: base}
	case ttl:
		return &pluginStateTTL{pluginStateStore: base}
	case condDelete:
		return &pluginStateDelete{pluginStateStore: base}
	default:
		return base
	}
}

type pluginStateStore struct {
	env    *Environment
	plugin string
}

func (s *pluginStateStore) mapNamespace(namespace string) (string, error) {
	if strings.TrimSpace(s.plugin) == "" {
		return "", fmt.Errorf("%w: plugin name is required", plugin.ErrStateNamespaceForbidden)
	}
	if namespace == "" {
		return namespace, state.ValidateNamespace(namespace)
	}
	manifest, hasManifest := s.env.registry.Manifest(s.plugin)
	if hasManifest && manifest.Source == plugin.SourceWASM {
		prefix := s.env.wasmNamespacePrefix(s.plugin)
		if namespace == prefix || strings.HasPrefix(namespace, prefix+"/") {
			return namespace, nil
		}
		return s.deny(namespace, "outside wasm plugin scope")
	}
	// 与 plugin.Host 的 ownedStateStore 保持一致：interaction 是框架共享状态空间，
	// 在核心保留/声明检查之前放行；WASM 分支已在上方提前返回。
	if core.IsSharedFrameworkStateNamespace(namespace) {
		return namespace, nil
	}
	if plugin.IsReservedCoreStateNamespace(namespace) {
		return s.deny(namespace, "core framework namespace")
	}
	var declared map[string]bool
	if hasManifest {
		declared = declaredNamespaces(manifest)
	}
	if len(declared) > 0 {
		for owned := range declared {
			if namespace == owned || strings.HasPrefix(namespace, owned+"/") {
				return namespace, nil
			}
		}
		if owner, exists := s.owner(namespace); exists && owner != s.plugin {
			return s.deny(namespace, "owned by plugin "+owner)
		}
		return s.deny(namespace, "namespace is not declared by plugin")
	}
	if owner, exists := s.owner(namespace); exists && owner != s.plugin {
		return s.deny(namespace, "owned by plugin "+owner)
	}
	return "plugin/" + s.plugin + "/" + namespace, nil
}

func (e *Environment) wasmNamespacePrefix(pluginName string) string {
	if e.scope == plugin.ScopeAccount {
		return "wasm/" + e.account.Key() + "/" + pluginName
	}
	return "wasm/" + pluginName
}

func (s *pluginStateStore) owner(namespace string) (string, bool) {
	if owner, ok := plugin.BuiltinStateNamespaceOwner(namespace); ok {
		return owner, true
	}
	if s.env.registry == nil {
		return "", false
	}
	return s.env.registry.StateNamespaceOwner(namespace)
}

func (s *pluginStateStore) deny(namespace, reason string) (string, error) {
	return "", fmt.Errorf("%w: plugin %q namespace %q: %s",
		plugin.ErrStateNamespaceForbidden, s.plugin, namespace, reason)
}

func (s *pluginStateStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return nil, err
	}
	return s.env.state.Get(ctx, mapped, key)
}

func (s *pluginStateStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return err
	}
	return s.env.state.Put(ctx, mapped, key, value, opts...)
}

func (s *pluginStateStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	return s.env.state.CAS(ctx, mapped, key, old, new)
}

func (s *pluginStateStore) Delete(ctx context.Context, namespace, key string) error {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return err
	}
	return s.env.state.Delete(ctx, mapped, key)
}

func (s *pluginStateStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return nil, err
	}
	return s.env.state.List(ctx, mapped, prefix, limit)
}

type pluginStateTTL struct{ *pluginStateStore }

func (s *pluginStateTTL) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	base, ok := s.env.state.(state.TTLCAS)
	if !ok {
		return false, state.ErrUnsupportedOperation
	}
	return base.CASWithTTL(ctx, mapped, key, old, new, ttl)
}

type pluginStateDelete struct{ *pluginStateStore }

func (s *pluginStateDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	base, ok := s.env.state.(state.CondDelete)
	if !ok {
		return false, state.ErrUnsupportedOperation
	}
	return base.DeleteIf(ctx, mapped, key, old)
}

type pluginStateTTLDelete struct{ *pluginStateStore }

func (s *pluginStateTTLDelete) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	base, ok := s.env.state.(state.TTLCAS)
	if !ok {
		return false, state.ErrUnsupportedOperation
	}
	return base.CASWithTTL(ctx, mapped, key, old, new, ttl)
}

func (s *pluginStateTTLDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	mapped, err := s.mapNamespace(namespace)
	if err != nil {
		return false, err
	}
	base, ok := s.env.state.(state.CondDelete)
	if !ok {
		return false, state.ErrUnsupportedOperation
	}
	return base.DeleteIf(ctx, mapped, key, old)
}

func declaredNamespaces(m plugin.Manifest) map[string]bool {
	out := make(map[string]bool, len(m.StateNamespaces)+len(m.RebuildableStateNamespaces))
	for _, ns := range m.StateNamespaces {
		out[ns] = false
	}
	for _, ns := range m.RebuildableStateNamespaces {
		out[ns] = true
	}
	return out
}

var (
	_ state.Store      = (*pluginStateStore)(nil)
	_ state.TTLCAS     = (*pluginStateTTL)(nil)
	_ state.CondDelete = (*pluginStateDelete)(nil)
	_ state.TTLCAS     = (*pluginStateTTLDelete)(nil)
	_ state.CondDelete = (*pluginStateTTLDelete)(nil)
)
