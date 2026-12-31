package runtime

import (
	"context"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
)

// #895 回归：ChatRunnerSet 通过 PickTable 在真实两档就绪队列中遵守
// InteractiveWeight:BulkWeight 的稳态周期序列，而非固定 bulk 权重 1。
func TestChatRunnerWeightedPriorityRatio895(t *testing.T) {
	ctx := context.Background()
	const (
		interactiveWeight = 1
		bulkWeight        = 3
		interactiveCount  = 4
		bulkCount         = 12
	)
	var mu sync.Mutex
	var order []string
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	set := NewChatRunnerSetWithOptions(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
		once.Do(func() {
			close(started)
			<-release
		})
		mu.Lock()
		order = append(order, e.Chat.ID)
		mu.Unlock()
		return nil
	}), ChatRunnerOptions{
		Workers:           1,
		QueueSize:         128,
		MaxBatch:          1,
		InteractiveWeight: interactiveWeight,
		BulkWeight:        bulkWeight,
	}, nil)

	if err := set.SubmitClass(ctx, qos.ClassBulk, chatEvent("gate", 0)); err != nil {
		t.Fatalf("Submit gate: %v", err)
	}
	<-started
	for i := range bulkCount {
		if err := set.SubmitClass(ctx, qos.ClassBulk, chatEvent("bulk-"+itoa(i), uint64(i))); err != nil {
			t.Fatalf("Submit bulk #%d: %v", i, err)
		}
	}
	for i := range interactiveCount {
		if err := set.SubmitClass(ctx, qos.ClassInteractive, chatEvent("interactive-"+itoa(i), uint64(i))); err != nil {
			t.Fatalf("Submit interactive #%d: %v", i, err)
		}
	}
	close(release)
	if err := set.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 1+bulkCount+interactiveCount {
		t.Fatalf("handled %d events, want %d: %v", len(order), 1+bulkCount+interactiveCount, order)
	}
	expected := make([]string, 0, bulkCount+interactiveCount)
	for cycle := range interactiveCount {
		expected = append(expected, "interactive-"+itoa(cycle))
		for slot := range bulkWeight {
			expected = append(expected, "bulk-"+itoa(cycle*bulkWeight+slot))
		}
	}
	for i, want := range expected {
		if got := order[i+1]; got != want {
			t.Fatalf("order[%d] = %q, want %q (sequence=%v)", i+1, got, want, order)
		}
	}
}
