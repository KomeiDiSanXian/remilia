package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type stateCapture731 struct {
	store state.Store
}

func captureStateRegistry731(t *testing.T, sink *stateCapture731) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion:      "v2",
				Name:            "statecapture731",
				Version:         "1.0.0",
				Scope:           plugin.ScopeAccount,
				Source:          plugin.SourceBuiltin,
				Isolation:       plugin.IsolationInProc,
				StateNamespaces: []string{"fence731"},
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				sink.store = pctx.State
				return nil, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	return reg
}

// 回归 #731：生产装配路径必须把账号共享状态接到 runtime lease fence；
// RevokeOwnership 后插件写入被拒绝，重新获取更高 epoch 后旧 epoch 仍被拒绝。
func TestBuildRuntimeAccountStateFenced731(t *testing.T) {
	dir := t.TempDir()
	cfg, ac := baseConfig(dir)
	capture := &stateCapture731{}
	rt, err := BuildRuntimeWithOptions(context.Background(), cfg, ac, Deps{
		Registry: captureStateRegistry731(t, capture),
		Logger:   slog.Default(),
	}, RuntimeOptions{Outbox: &noopOutbox{}, State: state.NewMemory()})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	if capture.store == nil {
		t.Fatal("plugin did not receive Context.State")
	}
	ctx := context.Background()
	if err := capture.store.Put(ctx, "fence731", "key", []byte("local")); err != nil {
		t.Fatalf("initial Put under local ownership: %v", err)
	}

	rt.RevokeOwnership()
	if err := capture.store.Put(ctx, "fence731", "key", []byte("stale")); !errors.Is(err, state.ErrNotOwned) {
		t.Fatalf("Put after RevokeOwnership = %v, want ErrNotOwned", err)
	}
	if ok, err := capture.store.CAS(ctx, "fence731", "key", []byte("local"), []byte("stale")); !errors.Is(err, state.ErrNotOwned) || ok {
		t.Fatalf("CAS after RevokeOwnership = %v/%v, want false/ErrNotOwned", ok, err)
	}
	if got, err := capture.store.Get(ctx, "fence731", "key"); err != nil || string(got) != "local" {
		t.Fatalf("state after rejected writes = %q/%v, want local/nil", got, err)
	}

	// 新 owner epoch=2 接管；旧 epoch 上下文继续被拒绝，当前 epoch 可写。
	rt.SetLease("node-b", 2)
	if err := capture.store.Put(state.WithEpoch(ctx, 1), "fence731", "key", []byte("old-epoch")); !errors.Is(err, state.ErrNotOwned) {
		t.Fatalf("Put with stale epoch = %v, want ErrNotOwned", err)
	}
	if err := capture.store.Put(state.WithEpoch(ctx, 2), "fence731", "key", []byte("epoch-2")); err != nil {
		t.Fatalf("Put with current epoch: %v", err)
	}
	if got, err := capture.store.Get(ctx, "fence731", "key"); err != nil || string(got) != "epoch-2" {
		t.Fatalf("state after current epoch write = %q/%v, want epoch-2/nil", got, err)
	}
}
