package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBuildLeaseMemoryBackend 验证 memory 租约可获取/释放，且 closer 幂等可用。
func TestBuildLeaseMemoryBackend(t *testing.T) {
	cfg := &Config{
		Node: NodeConfig{ID: "node-a"},
		HA:   HAConfig{Lease: LeaseConfig{Backend: "memory"}},
	}
	assigner, closer, err := buildLease(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildLease memory: %v", err)
	}
	if assigner == nil || closer == nil {
		t.Fatalf("assigner=%t closer=%t, want both non-nil", assigner != nil, closer != nil)
	}
	t.Cleanup(func() { _ = closer() })

	lease, err := assigner.Acquire(context.Background(), "account/t/p/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if lease.Key != "account/t/p/a" || lease.Epoch == 0 {
		t.Fatalf("lease = %+v, want key and non-zero epoch", lease)
	}
	if err := assigner.Release(context.Background(), lease); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := closer(); err != nil {
		t.Fatalf("first closer: %v", err)
	}
	if err := closer(); err != nil {
		t.Fatalf("second closer should be safe: %v", err)
	}
}

// TestBuildLeaseFileBackendCloseReleasesHeldLeases 验证 file 后端把配置传递到
// 实际文件租约：owner 生效、epoch 单调持久化，关闭 closer 会释放仍持有的锁，
// 新的 owner 可以接管并拿到递增值。
func TestBuildLeaseFileBackendCloseReleasesHeldLeases(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "leases")
	cfg := &Config{
		Node: NodeConfig{ID: "node-a"},
		HA:   HAConfig{Lease: LeaseConfig{Backend: "file", Dir: dir}},
	}
	first, closeFirst, err := buildLease(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildLease file: %v", err)
	}
	closedFirst := false
	t.Cleanup(func() {
		if !closedFirst {
			_ = closeFirst()
		}
	})
	firstLease, err := first.Acquire(context.Background(), "account/t/p/a", time.Minute)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if firstLease.Owner != "node-a" || firstLease.Epoch != 1 {
		t.Fatalf("first lease = %+v, want owner=node-a epoch=1", firstLease)
	}
	if err := closeFirst(); err != nil {
		t.Fatalf("close first assigner: %v", err)
	}
	closedFirst = true
	if err := closeFirst(); err != nil {
		t.Fatalf("close first assigner twice should be safe: %v", err)
	}

	cfg.Node.ID = "node-b"
	second, closeSecond, err := buildLease(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildLease second: %v", err)
	}
	t.Cleanup(func() { _ = closeSecond() })
	secondLease, err := second.Acquire(context.Background(), "account/t/p/a", time.Minute)
	if err != nil {
		t.Fatalf("second Acquire after close: %v", err)
	}
	if secondLease.Owner != "node-b" || secondLease.Epoch != 2 {
		t.Fatalf("second lease = %+v, want owner=node-b epoch=2", secondLease)
	}
}

// TestBuildLeaseValidationAndErrorPaths 覆盖 buildLease 的参数校验与错误路径，
// 全部在连接外部服务之前失败（不依赖 Redis/etcd/Kubernetes）。
func TestBuildLeaseValidationAndErrorPaths(t *testing.T) {
	// 确保本测试不依赖宿主环境中的 K8s 注入变量。
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	cases := []struct {
		name string
		cfg  *Config
		want string
	}{
		{
			name: "unsupported backend",
			cfg:  &Config{Node: NodeConfig{ID: "node-a"}, HA: HAConfig{Lease: LeaseConfig{Backend: "bogus"}}},
			want: `unsupported lease backend "bogus"`,
		},
		{
			name: "file empty dir",
			cfg:  &Config{Node: NodeConfig{ID: "node-a"}, HA: HAConfig{Lease: LeaseConfig{Backend: "file"}}},
			want: "dir is required",
		},
		{
			name: "file empty owner",
			cfg:  &Config{HA: HAConfig{Lease: LeaseConfig{Backend: "file", Dir: t.TempDir()}}},
			want: "owner is required",
		},
		{
			name: "file dir is regular file",
			cfg:  &Config{Node: NodeConfig{ID: "node-a"}, HA: HAConfig{Lease: LeaseConfig{Backend: "file", Dir: blocker}}},
			want: "mkdir",
		},
		{
			name: "redis empty owner",
			cfg:  &Config{HA: HAConfig{Lease: LeaseConfig{Backend: "redis"}}},
			want: "owner is required",
		},
		{
			name: "redis owner with pipe",
			cfg:  &Config{Node: NodeConfig{ID: "bad|owner"}, HA: HAConfig{Lease: LeaseConfig{Backend: "redis"}}},
			want: "must not contain '|'",
		},
		{
			name: "etcd empty owner",
			cfg:  &Config{HA: HAConfig{Lease: LeaseConfig{Backend: "etcd"}}},
			want: "owner is required",
		},
		{
			name: "k8s empty owner",
			cfg:  &Config{HA: HAConfig{Lease: LeaseConfig{Backend: "k8s"}}},
			want: "owner is required",
		},
		{
			name: "k8s missing service env",
			cfg:  &Config{Node: NodeConfig{ID: "node-a"}, HA: HAConfig{Lease: LeaseConfig{Backend: "k8s"}}},
			want: "KUBERNETES_SERVICE_HOST/PORT not set",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assigner, closer, err := buildLease(context.Background(), tc.cfg)
			if err == nil {
				t.Fatal("buildLease should fail")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
			if assigner != nil || closer != nil {
				t.Fatalf("failed buildLease returned assigner=%t closer=%t, want nil/nil", assigner != nil, closer != nil)
			}
		})
	}
}
