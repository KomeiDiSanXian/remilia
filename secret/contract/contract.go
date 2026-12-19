// Package contract 定义 secret.Provider 的一致性契约套件（#429）。
//
// 外部 Vault/KMS/云 provider 应实现 secret.Provider 并在测试中调用 Run，
// 以证明版本解析、缺失/过期错误、取消、错误脱敏与 Check 语义一致。
package contract

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// Fixture 是一个临时 provider 及其测试数据写入回调。
type Fixture struct {
	Provider secret.Provider
	// Set 写入/更新 name@version（version 空表示未版本化）的值与可选过期时间。
	Set func(t *testing.T, name, version, value string, expires *time.Time)
}

// Factory 为单个子测试构造独立 provider 与存储。
type Factory func(t *testing.T) Fixture

const testNow = "2026-12-19T00:00:00Z"

// Run 执行 provider 契约套件。
func Run(t *testing.T, factory Factory) {
	t.Helper()
	now, err := time.Parse(time.RFC3339, testNow)
	if err != nil {
		t.Fatalf("parse fixed now: %v", err)
	}
	newResolver := func(t *testing.T, fx Fixture) *secret.Resolver {
		t.Helper()
		r, err := secret.NewResolver(secret.Config{}, secret.ResolverOptions{
			Now:       func() time.Time { return now },
			Providers: []secret.Provider{fx.Provider},
		})
		if err != nil {
			t.Fatalf("NewResolver: %v", err)
		}
		return r
	}
	ref := func(fx Fixture, name, version string) string {
		out := "secret:" + fx.Provider.Name() + "/" + name
		if version != "" {
			out += "@" + version
		}
		return out
	}

	t.Run("ResolveUnversionedAndVersioned", func(t *testing.T) {
		fx := factory(t)
		fx.Set(t, "plain", "", "value-v1", nil)
		fx.Set(t, "plain", "v2", "value-v2", nil)
		r := newResolver(t, fx)
		got, err := r.Resolve(context.Background(), ref(fx, "plain", ""))
		if err != nil || got.Value != "value-v1" {
			t.Fatalf("unversioned = (%+v, %v), want value-v1", got, err)
		}
		got, err = r.Resolve(context.Background(), ref(fx, "plain", "v2"))
		if err != nil || got.Value != "value-v2" {
			t.Fatalf("versioned = (%+v, %v), want value-v2", got, err)
		}
	})

	t.Run("ResolveSpecialAndEmptyValues", func(t *testing.T) {
		fx := factory(t)
		fx.Set(t, "special", "", "  p@ss 值\nsecond-line\t ", nil)
		fx.Set(t, "empty", "", "", nil)
		r := newResolver(t, fx)
		got, err := r.Resolve(context.Background(), ref(fx, "special", ""))
		if err != nil || got.Value != "  p@ss 值\nsecond-line\t " {
			t.Fatalf("special = (%q, %v)", got.Value, err)
		}
		got, err = r.Resolve(context.Background(), ref(fx, "empty", ""))
		if err != nil || got.Value != "" {
			t.Fatalf("empty = (%q, %v)", got.Value, err)
		}
	})

	t.Run("MissingReturnsTypedNotFound", func(t *testing.T) {
		fx := factory(t)
		r := newResolver(t, fx)
		_, err := r.Resolve(context.Background(), ref(fx, "missing", ""))
		if !errors.Is(err, secret.ErrNotFound) {
			t.Fatalf("missing error = %v, want ErrNotFound", err)
		}
		if strings.Contains(err.Error(), "missing-secret-value") {
			t.Fatalf("error leaked value: %v", err)
		}
	})

	t.Run("ExpiredReturnsTypedExpired", func(t *testing.T) {
		fx := factory(t)
		past := now.Add(-time.Hour)
		fx.Set(t, "old", "v1", "old-secret-value", &past)
		r := newResolver(t, fx)
		_, err := r.Resolve(context.Background(), ref(fx, "old", "v1"))
		if !errors.Is(err, secret.ErrExpired) {
			t.Fatalf("expired error = %v, want ErrExpired", err)
		}
		if strings.Contains(err.Error(), "old-secret-value") {
			t.Fatalf("expired error leaked value: %v", err)
		}
	})

	t.Run("FutureExpiryIsValid", func(t *testing.T) {
		fx := factory(t)
		future := now.Add(24 * time.Hour)
		fx.Set(t, "fresh", "", "fresh-secret-value", &future)
		r := newResolver(t, fx)
		got, err := r.Resolve(context.Background(), ref(fx, "fresh", ""))
		if err != nil || got.Value != "fresh-secret-value" {
			t.Fatalf("future = (%q, %v)", got.Value, err)
		}
	})

	t.Run("CanceledContextReturnsPromptly", func(t *testing.T) {
		fx := factory(t)
		fx.Set(t, "cancel", "", "cancel-secret-value", nil)
		r := newResolver(t, fx)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := r.Resolve(ctx, ref(fx, "cancel", ""))
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled resolve = %v, want context.Canceled", err)
		}
	})

	t.Run("CheckAndHealthyProvider", func(t *testing.T) {
		fx := factory(t)
		r := newResolver(t, fx)
		if err := r.CheckProvider(context.Background(), fx.Provider.Name()); err != nil {
			t.Fatalf("CheckProvider: %v", err)
		}
	})
}
