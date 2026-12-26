package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type jobRecord736 struct {
	Owner string `json:"owner"`
	Epoch uint64 `json:"epoch"`
}

// 回归 #736：managed scheduler ownership 把 synthetic local/0 视为未持有，
// 真实 lease 设置后透传 ownership。
func TestManagedSchedulerOwnershipSyntheticLocalIsNotOwner736(t *testing.T) {
	fence := runtime.NewLeaseFence()
	fence.SetLease("local", 0)
	own := managedSchedulerOwnership{fence: fence}
	if own.Owned() {
		t.Fatal("synthetic local/0 must not be treated as scheduler owner")
	}
	if own.Owner() != "local" || own.Epoch() != 0 {
		t.Fatalf("synthetic ownership = %s/%d, want local/0", own.Owner(), own.Epoch())
	}
	fence.SetLease("node-a", 1)
	if !own.Owned() || own.Owner() != "node-a" || own.Epoch() != 1 {
		t.Fatalf("real lease ownership = owned:%v %s/%d, want true node-a/1", own.Owned(), own.Owner(), own.Epoch())
	}
	fence.SetOwned(false)
	if own.Owned() {
		t.Fatal("revoked fence must report not owned")
	}
}

// 回归 #736：standby Prepare 注册 scheduler job 不覆盖 active owner 记录，
// 新注册元数据不写入 synthetic Owner=local/Epoch=0。
func TestStandbyPrepareDoesNotOverwriteActiveOwnerJobRecord736(t *testing.T) {
	ctx := context.Background()
	shared := state.NewMemory()
	noop := func(context.Context) error { return nil }

	ownerFence := runtime.NewLeaseFence()
	ownerFence.SetLease("node-a", 1)
	ownerSched := scheduler.New(
		scheduler.WithState(shared),
		scheduler.WithNamespace("scheduler"),
		scheduler.WithOwnership(managedSchedulerOwnership{fence: ownerFence}),
	)
	if err := ownerSched.Every("job-a", time.Minute, noop); err != nil {
		t.Fatalf("owner Every: %v", err)
	}
	rawOwner, err := shared.Get(ctx, "scheduler", "job/job-a")
	if err != nil {
		t.Fatalf("owner job record missing: %v", err)
	}
	var ownerRec jobRecord736
	if err := jsonx.Unmarshal(rawOwner, &ownerRec); err != nil {
		t.Fatalf("decode owner record: %v", err)
	}
	if ownerRec.Owner != "node-a" || ownerRec.Epoch != 1 {
		t.Fatalf("owner record = %+v, want owner node-a epoch 1", ownerRec)
	}

	standbyFence := runtime.NewLeaseFence()
	standbyFence.SetLease("local", 0)
	standbySched := scheduler.New(
		scheduler.WithState(shared),
		scheduler.WithNamespace("scheduler"),
		scheduler.WithOwnership(managedSchedulerOwnership{fence: standbyFence}),
	)
	if err := standbySched.Every("job-a", time.Minute, noop); err != nil {
		t.Fatalf("standby Every existing job: %v", err)
	}
	rawAfter, err := shared.Get(ctx, "scheduler", "job/job-a")
	if err != nil {
		t.Fatalf("read job-a after standby prepare: %v", err)
	}
	if !bytes.Equal(rawAfter, rawOwner) {
		t.Fatalf("standby prepare overwrote active owner record:\nbefore=%s\nafter=%s", rawOwner, rawAfter)
	}

	if err := standbySched.Every("job-b", time.Minute, noop); err != nil {
		t.Fatalf("standby Every new job: %v", err)
	}
	rawNew, err := shared.Get(ctx, "scheduler", "job/job-b")
	if err != nil {
		t.Fatalf("standby new job record missing: %v", err)
	}
	var newRec jobRecord736
	if err := jsonx.Unmarshal(rawNew, &newRec); err != nil {
		t.Fatalf("decode new record: %v", err)
	}
	if newRec.Owner != "" || newRec.Epoch != 0 {
		t.Fatalf("standby new record = %+v, want empty owner/epoch", newRec)
	}

	// 取得真实 lease 后 ownership 生效。
	standbyFence.SetLease("node-b", 2)
	if !(managedSchedulerOwnership{fence: standbyFence}).Owned() {
		t.Fatal("real lease must enable managed scheduler ownership")
	}
}

func managedSchedulerTestRegistry736(t *testing.T, jobName string) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "standby736", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				if pctx.Scheduler == nil {
					return nil, errors.New("scheduler missing")
				}
				return nil, pctx.Scheduler.Every(jobName, time.Hour, func(context.Context) error { return nil })
			},
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	return reg
}

// 回归 #736：managed runtime 在未 active 时不暴露 Admin handle/inventory；
// Prepare 阶段 scheduler 记录不写 synthetic owner；非 managed 行为保持。
func TestBuildRuntimeManagedAdminAndSchedulerWiring736(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg, ac := baseConfig(dir)
	admin := NewAdmin()
	rawState := state.NewMemory()
	rt, err := BuildRuntimeWithOptions(ctx, cfg, ac, Deps{
		Registry: managedSchedulerTestRegistry736(t, "managed-job"),
		Logger:   slog.Default(),
		Admin:    admin,
	}, RuntimeOptions{Outbox: &noopOutbox{}, State: rawState, Managed: true})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions managed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })

	if _, ok := admin.Handle(ac.AccountRef()); ok {
		t.Fatal("managed runtime before Start must not expose admin handle")
	}
	if inv := admin.PluginInventory(); len(inv) != 0 {
		t.Fatalf("managed inactive plugin inventory = %+v, want empty", inv)
	}
	if jobs, err := admin.JobsAll(ctx); err != nil || len(jobs) != 0 {
		t.Fatalf("managed inactive JobsAll = %+v/%v, want empty/nil", jobs, err)
	}
	if _, err := admin.Plugins(ctx, ac.AccountRef(), control.PluginReload, "standby736"); err == nil {
		t.Fatal("managed inactive admin operation must be rejected")
	}
	raw, err := rawState.Get(ctx, ac.AccountRef().Key()+"/scheduler", "job/managed-job")
	if err != nil {
		t.Fatalf("managed scheduler record missing: %v", err)
	}
	var rec jobRecord736
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode managed record: %v", err)
	}
	if rec.Owner != "" || rec.Epoch != 0 {
		t.Fatalf("managed Prepare wrote synthetic scheduler owner: %+v", rec)
	}

	// 非 managed 直接构造保持既有行为：admin handle 立即注册，scheduler 视 local/0 为 owned。
	plainAdmin := NewAdmin()
	plainCfg, plainAC := baseConfig(t.TempDir())
	plainState := state.NewMemory()
	plainRT, err := BuildRuntimeWithOptions(ctx, plainCfg, plainAC, Deps{
		Registry: managedSchedulerTestRegistry736(t, "plain-job"),
		Logger:   slog.Default(),
		Admin:    plainAdmin,
	}, RuntimeOptions{Outbox: &noopOutbox{}, State: plainState})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions non-managed: %v", err)
	}
	t.Cleanup(func() { _ = plainRT.Stop(context.Background()) })
	if _, ok := plainAdmin.Handle(plainAC.AccountRef()); !ok {
		t.Fatal("non-managed runtime must keep admin handle registered before Start")
	}
	plainRaw, err := plainState.Get(ctx, plainAC.AccountRef().Key()+"/scheduler", "job/plain-job")
	if err != nil {
		t.Fatalf("non-managed scheduler record missing: %v", err)
	}
	var plainRec jobRecord736
	if err := jsonx.Unmarshal(plainRaw, &plainRec); err != nil {
		t.Fatalf("decode plain record: %v", err)
	}
	if plainRec.Owner != "local" || plainRec.Epoch != 0 {
		t.Fatalf("non-managed local owner = %+v, want local/0", plainRec)
	}
}

// 回归 #736：AccountAdmin active predicate 拒绝未激活账号的直接与通过 Admin 的操作。
func TestAccountAdminActivePredicate736(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "predicate"}
	active := false
	handle := NewAccountAdmin(account, nil, nil, nil, nil)
	handle.SetActivePredicate(func() bool { return active })
	admin := NewAdmin()
	admin.Register(handle)
	ctx := context.Background()

	if _, ok := admin.Handle(account); ok {
		t.Fatal("inactive handle must not be returned")
	}
	if _, err := admin.Jobs(ctx, account); err == nil {
		t.Fatal("inactive admin Jobs must fail")
	}
	var opErr *control.OpError
	if _, err := handle.Jobs(ctx, account); !errors.As(err, &opErr) || opErr.Kind != control.OpNotFound {
		t.Fatalf("inactive direct Jobs err = %v, want NotFound", err)
	}
	if jobs, err := admin.JobsAll(ctx); err != nil || len(jobs) != 0 {
		t.Fatalf("inactive JobsAll = %+v/%v, want empty/nil", jobs, err)
	}
	if inv := admin.PluginInventory(); len(inv) != 0 {
		t.Fatalf("inactive PluginInventory = %+v, want empty", inv)
	}
	if metrics := admin.JobMetrics(); len(metrics) != 0 {
		t.Fatalf("inactive JobMetrics = %+v, want empty", metrics)
	}

	active = true
	if h, ok := admin.Handle(account); !ok || h != handle {
		t.Fatalf("active handle = %v/%v, want handle", h, ok)
	}
	if jobs, err := handle.Jobs(ctx, account); err != nil || len(jobs) != 0 {
		t.Fatalf("active direct Jobs = %+v/%v, want empty/nil", jobs, err)
	}
}
