package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// 回归 #739：start 阶段超时后 startOne 完成清理，重试 Drain 必须幂等返回
// stopped 成功并保留已知 epoch，而不是 ErrNotOwned。
func TestManagerDrainPartialStartRetry739(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-partial-start-739"}
		leases := lease.NewMemory()
		t.Cleanup(leases.Close)
		src := newBlockingConnectSource(account, true)
		var calls atomic.Int32
		mgr := newRaceManager637(t, leases, []identity.AccountRef{account}, &src, &calls)
		var releaseOnce sync.Once
		releaseSource := func() { releaseOnce.Do(func() { close(src.release) }) }
		defer func() {
			releaseSource()
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgr.Stop(stopCtx)
		}()

		startErr := make(chan error, 1)
		go func() { startErr <- mgr.Start(ctx, []identity.AccountRef{account}) }()
		waitSourceSignal637(t, "Connect entered", src.entered)

		shortCtx, cancelShort := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancelShort()
		res, err := mgr.Drain(shortCtx, account)
		var incomplete *DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != DrainStageStart {
			t.Fatalf("first Drain = %+v, %v; want DrainIncompleteError at start", res, err)
		}
		if res.Epoch != 1 || res.NextEpoch != 2 {
			t.Fatalf("incomplete start drain epoch = %d/%d, want 1/2", res.Epoch, res.NextEpoch)
		}

		// 释放阻塞的 Connect，让被取消的 startOne 完成清理并释放租约。
		releaseSource()
		select {
		case err := <-startErr:
			if err != nil {
				t.Fatalf("Start after drain abort = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return after releasing Connect")
		}
		// 等待 startOne defer 清理 starting 表项。
		deadline := time.After(5 * time.Second)
		for {
			mgr.mu.Lock()
			starting := mgr.starting[account.Key()] != nil
			entries := mgr.entries[account.Key()] != nil
			mgr.mu.Unlock()
			if !starting && !entries {
				break
			}
			select {
			case <-deadline:
				t.Fatal("start attempt did not finish cleanup")
			default:
			}
		}

		retryCtx, cancelRetry := context.WithTimeout(ctx, 5*time.Second)
		defer cancelRetry()
		retried, err := mgr.Drain(retryCtx, account)
		if err != nil {
			t.Fatalf("retry Drain error = %v, want nil", err)
		}
		if retried.Phase != DrainPhaseStopped || retried.Reason != lease.ReasonDrained {
			t.Fatalf("retry Drain = %+v, want stopped/drained", retried)
		}
		if retried.Epoch != 1 || retried.NextEpoch != 2 {
			t.Fatalf("retry epoch = %d/%d, want 1/2", retried.Epoch, retried.NextEpoch)
		}
		// 未知/未持有账号仍保持 ErrNotOwned。
		unknown := identity.AccountRef{Tenant: "t", Platform: "p", Account: "unknown-739"}
		if _, err := mgr.Drain(ctx, unknown); !errors.Is(err, ErrNotOwned) {
			t.Fatalf("unknown account Drain error = %v, want ErrNotOwned", err)
		}
		if len(mgr.Accounts()) != 0 {
			t.Fatalf("accounts after retry drain = %v, want none", mgr.Accounts())
		}
	})
}
