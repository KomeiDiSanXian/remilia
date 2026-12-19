package app

import (
	"errors"
	"strings"
	"testing"
)

// TestCleanupStackLIFOJoinTransientAndOnce626 回归 #626：cleanup stack 逆序执行
// 全部步骤、聚合错误、transient 仅失败时执行、Transfer 幂等只执行一次。
func TestCleanupStackLIFOJoinTransientAndOnce626(t *testing.T) {
	stack := &cleanupStack{}
	var order []string
	stack.Push("first", func() error {
		order = append(order, "first")
		return errors.New("first failed")
	})
	stack.PushTransient("connectors", func() error {
		order = append(order, "connectors")
		return nil
	})
	stack.Push("second", func() error {
		order = append(order, "second")
		return errors.New("second failed")
	})
	err := stack.Unwind()
	if err == nil || !strings.Contains(err.Error(), "cleanup second: second failed") ||
		!strings.Contains(err.Error(), "cleanup first: first failed") {
		t.Fatalf("Unwind error = %v, want joined named errors", err)
	}
	want := []string{"second", "connectors", "first"}
	if len(order) != len(want) {
		t.Fatalf("Unwind order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("Unwind order = %v, want %v", order, want)
		}
	}
	if err := stack.Unwind(); err != nil {
		t.Fatalf("second Unwind = %v, want nil", err)
	}

	// Transfer 只执行持久条目且只执行一次（包括错误结果）。
	stack.Push("persist-first", func() error { order = append(order, "p1"); return nil })
	stack.PushTransient("only-on-failure", func() error { order = append(order, "transient"); return nil })
	stack.Push("persist-second", func() error { order = append(order, "p2"); return errors.New("transfer failed") })
	order = nil
	onStop := stack.Transfer()
	if err := onStop(); err == nil || !strings.Contains(err.Error(), "persist-second") || !strings.Contains(err.Error(), "transfer failed") {
		t.Fatalf("Transfer error = %v", err)
	}
	if err := onStop(); err == nil || !strings.Contains(err.Error(), "transfer failed") {
		t.Fatalf("second Transfer call error = %v, want cached error", err)
	}
	want = []string{"p2", "p1"}
	if len(order) != len(want) || order[0] != want[0] || order[1] != want[1] {
		t.Fatalf("Transfer order = %v, want %v (transient omitted, once)", order, want)
	}
	if err := stack.Unwind(); err != nil {
		t.Fatalf("Unwind after Transfer = %v, want nil", err)
	}
}
