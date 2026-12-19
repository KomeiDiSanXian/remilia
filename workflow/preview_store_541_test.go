package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func assertPreviewStateDiffs541(t *testing.T, label string, got []StateDiff, want ...StateDiff) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %+v, want %+v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s[%d] = %+v, want %+v", label, i, got[i], want[i])
		}
	}
}

// 回归 #541：mark 之后的同 key 写入必须产生精确增量，早期快照与聚合视图互不影响。
func TestPreviewStoreSameKeyAfterMarkKeepsExactDeltaAndStableSnapshots541(t *testing.T) {
	ctx := t.Context()
	preview := NewPreviewStore(nil)
	if err := preview.Put(ctx, "ns", "k", []byte("one")); err != nil {
		t.Fatal(err)
	}
	firstSnapshot := preview.DiffsFrom(0)
	if mark := preview.Mark(); mark != 1 {
		t.Fatalf("mark after first write = %d, want 1", mark)
	}
	mark := preview.Mark()
	if err := preview.Put(ctx, "ns", "k", []byte("two")); err != nil {
		t.Fatal(err)
	}
	deltaAfterSecond := preview.DiffsFrom(mark)
	assertPreviewStateDiffs541(t, "DiffsFrom(mark)", deltaAfterSecond,
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "one", After: "two"})
	assertPreviewStateDiffs541(t, "earlier snapshot", firstSnapshot,
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "one"})
	assertPreviewStateDiffs541(t, "aggregate after second write", preview.Diffs(),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "two"})

	if err := preview.Put(ctx, "ns", "k", []byte("three")); err != nil {
		t.Fatal(err)
	}
	assertPreviewStateDiffs541(t, "captured delta after later write", deltaAfterSecond,
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "one", After: "two"})
	assertPreviewStateDiffs541(t, "DiffsFrom(mark) after later write", preview.DiffsFrom(mark),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "one", After: "two"},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "two", After: "three"})
	assertPreviewStateDiffs541(t, "earlier snapshot after later write", firstSnapshot,
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "one"})
	assertPreviewStateDiffs541(t, "full change log", preview.DiffsFrom(0),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "one"},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "one", After: "two"},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "two", After: "three"})
	assertPreviewStateDiffs541(t, "final aggregate", preview.Diffs(),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "three"})

	// 重复读取返回独立副本，修改返回值不影响内部状态。
	copyA := preview.DiffsFrom(0)
	copyB := preview.DiffsFrom(0)
	if len(copyA) != 3 || copyA[0] != copyB[0] {
		t.Fatalf("repeated DiffsFrom mismatch: %+v vs %+v", copyA, copyB)
	}
	copyA[0].After = "mutated"
	if got := preview.DiffsFrom(0)[0].After; got != "one" {
		t.Fatalf("returned diff alias mutated internal log: %q", got)
	}
}

func TestPreviewStoreMarksAreStableCursorsAndResetClearsState541(t *testing.T) {
	ctx := t.Context()
	preview := NewPreviewStore(nil)
	mark0 := preview.Mark()
	if mark0 != 0 {
		t.Fatalf("initial mark = %d, want 0", mark0)
	}
	if err := preview.Put(ctx, "ns", "a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	mark1 := preview.Mark()
	if err := preview.Put(ctx, "ns", "b", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := preview.Put(ctx, "ns", "a", []byte("2")); err != nil {
		t.Fatal(err)
	}
	mark2 := preview.Mark()
	assertPreviewStateDiffs541(t, "DiffsFrom(0)", preview.DiffsFrom(mark0),
		StateDiff{Namespace: "ns", Key: "a", Op: "set", Before: "", After: "1"},
		StateDiff{Namespace: "ns", Key: "b", Op: "set", Before: "", After: "1"},
		StateDiff{Namespace: "ns", Key: "a", Op: "set", Before: "1", After: "2"})
	assertPreviewStateDiffs541(t, "DiffsFrom(mark1)", preview.DiffsFrom(mark1),
		StateDiff{Namespace: "ns", Key: "b", Op: "set", Before: "", After: "1"},
		StateDiff{Namespace: "ns", Key: "a", Op: "set", Before: "1", After: "2"})
	assertPreviewStateDiffs541(t, "DiffsFrom(mark2)", preview.DiffsFrom(mark2))
	assertPreviewStateDiffs541(t, "negative mark", preview.DiffsFrom(-5), preview.DiffsFrom(0)...)
	assertPreviewStateDiffs541(t, "large mark", preview.DiffsFrom(99))

	if err := preview.Put(ctx, "ns", "c", []byte("1")); err != nil {
		t.Fatal(err)
	}
	mark3 := preview.Mark()
	if mark3 != 4 {
		t.Fatalf("mark3 = %d, want 4", mark3)
	}
	assertPreviewStateDiffs541(t, "DiffsFrom(mark1) after c", preview.DiffsFrom(mark1),
		StateDiff{Namespace: "ns", Key: "b", Op: "set", Before: "", After: "1"},
		StateDiff{Namespace: "ns", Key: "a", Op: "set", Before: "1", After: "2"},
		StateDiff{Namespace: "ns", Key: "c", Op: "set", Before: "", After: "1"})
	assertPreviewStateDiffs541(t, "DiffsFrom(mark2) after c", preview.DiffsFrom(mark2),
		StateDiff{Namespace: "ns", Key: "c", Op: "set", Before: "", After: "1"})
	assertPreviewStateDiffs541(t, "aggregate first-touch order", preview.Diffs(),
		StateDiff{Namespace: "ns", Key: "a", Op: "set", Before: "", After: "2"},
		StateDiff{Namespace: "ns", Key: "b", Op: "set", Before: "", After: "1"},
		StateDiff{Namespace: "ns", Key: "c", Op: "set", Before: "", After: "1"})

	preview.Reset()
	if got := preview.Mark(); got != 0 {
		t.Fatalf("mark after Reset = %d, want 0", got)
	}
	if got := preview.Diffs(); len(got) != 0 {
		t.Fatalf("Diffs after Reset = %+v, want empty", got)
	}
	assertPreviewStateDiffs541(t, "DiffsFrom(old mark) after Reset", preview.DiffsFrom(mark3))
	if _, err := preview.Get(ctx, "ns", "a"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after Reset = %v, want ErrNotFound", err)
	}
	if err := preview.Put(ctx, "ns", "a", []byte("new")); err != nil {
		t.Fatal(err)
	}
	assertPreviewStateDiffs541(t, "DiffsFrom(0) after Reset", preview.DiffsFrom(0),
		StateDiff{Namespace: "ns", Key: "a", Op: "set", Before: "", After: "new"})
	assertPreviewStateDiffs541(t, "Diffs after Reset write", preview.Diffs(),
		StateDiff{Namespace: "ns", Key: "a", Op: "set", Before: "", After: "new"})
}

// 回归 #541：Delete/Put 循环与重复写同值都按每次写入进入变更日志，聚合视图仍保留。
func TestPreviewStoreDeletePutCyclesAndRepeatedEqualWrites541(t *testing.T) {
	ctx := t.Context()
	base := newMemoryTestStore(t)
	if err := base.Put(ctx, "ns", "k", []byte("base")); err != nil {
		t.Fatal(err)
	}
	preview := NewPreviewStore(base)
	mark0 := preview.Mark()
	if err := preview.Delete(ctx, "ns", "k"); err != nil {
		t.Fatal(err)
	}
	mark1 := preview.Mark()
	if mark1 != 1 {
		t.Fatalf("mark after delete = %d, want 1", mark1)
	}
	if err := preview.Put(ctx, "ns", "k", []byte("again")); err != nil {
		t.Fatal(err)
	}
	// 同值重复写入仍记录为该规则自己的变更事件（Before == After）。
	if err := preview.Put(ctx, "ns", "k", []byte("again")); err != nil {
		t.Fatal(err)
	}
	if err := preview.Delete(ctx, "ns", "k"); err != nil {
		t.Fatal(err)
	}
	// 删除当前不存在的键是 no-op，不追加差异。
	if err := preview.Delete(ctx, "ns", "k"); err != nil {
		t.Fatal(err)
	}
	if err := preview.Put(ctx, "ns", "k", []byte("recreated")); err != nil {
		t.Fatal(err)
	}
	mark2 := preview.Mark()
	if mark2 != 5 {
		t.Fatalf("mark after delete/put cycle = %d, want 5", mark2)
	}
	assertPreviewStateDiffs541(t, "delete/put log", preview.DiffsFrom(mark0),
		StateDiff{Namespace: "ns", Key: "k", Op: "delete", Before: "base", After: ""},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "again"},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "again", After: "again"},
		StateDiff{Namespace: "ns", Key: "k", Op: "delete", Before: "again", After: ""},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "recreated"})
	assertPreviewStateDiffs541(t, "DiffsFrom(mark1)", preview.DiffsFrom(mark1),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "again"},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "again", After: "again"},
		StateDiff{Namespace: "ns", Key: "k", Op: "delete", Before: "again", After: ""},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "recreated"})
	assertPreviewStateDiffs541(t, "DiffsFrom(mark2)", preview.DiffsFrom(mark2))
	assertPreviewStateDiffs541(t, "aggregate cycle", preview.Diffs(),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "base", After: "recreated"})
	if raw, err := base.Get(ctx, "ns", "k"); err != nil || string(raw) != "base" {
		t.Fatalf("base mutated by preview cycle = %q, %v", raw, err)
	}
	if got, err := preview.Get(ctx, "ns", "k"); err != nil || string(got) != "recreated" {
		t.Fatalf("preview final value = %q, %v", got, err)
	}

	// 独立验证重复同值写入在 mark 前后都有独立条目。
	preview2 := NewPreviewStore(nil)
	if err := preview2.Put(ctx, "ns", "same", []byte("v")); err != nil {
		t.Fatal(err)
	}
	sameMark := preview2.Mark()
	if err := preview2.Put(ctx, "ns", "same", []byte("v")); err != nil {
		t.Fatal(err)
	}
	assertPreviewStateDiffs541(t, "repeated equal DiffsFrom", preview2.DiffsFrom(sameMark),
		StateDiff{Namespace: "ns", Key: "same", Op: "set", Before: "v", After: "v"})
	assertPreviewStateDiffs541(t, "repeated equal aggregate", preview2.Diffs(),
		StateDiff{Namespace: "ns", Key: "same", Op: "set", Before: "", After: "v"})
}

func TestPreviewStoreCASDeleteIfAndTTLCASRecordSingleChanges541(t *testing.T) {
	ctx := t.Context()
	preview := NewPreviewStore(state.NewMemory())
	if ok, err := preview.CAS(ctx, "ns", "k", nil, []byte("1")); err != nil || !ok {
		t.Fatalf("initial CAS = %v, %v", ok, err)
	}
	mark := preview.Mark()
	if ok, err := preview.CAS(ctx, "ns", "k", []byte("wrong"), []byte("2")); err != nil || ok {
		t.Fatalf("mismatched CAS = %v, %v; want false, nil", ok, err)
	}
	if ok, err := preview.DeleteIf(ctx, "ns", "k", []byte("wrong")); err != nil || ok {
		t.Fatalf("mismatched DeleteIf = %v, %v; want false, nil", ok, err)
	}
	assertPreviewStateDiffs541(t, "failed CAS/DeleteIf must not log", preview.DiffsFrom(mark))

	if ok, err := preview.CAS(ctx, "ns", "k", []byte("1"), []byte("1")); err != nil || !ok {
		t.Fatalf("same-value CAS = %v, %v", ok, err)
	}
	if ok, err := preview.DeleteIf(ctx, "ns", "k", []byte("1")); err != nil || !ok {
		t.Fatalf("matching DeleteIf = %v, %v", ok, err)
	}
	if ok, err := preview.CAS(ctx, "ns", "k", nil, []byte("2")); err != nil || !ok {
		t.Fatalf("recreate CAS = %v, %v", ok, err)
	}
	assertPreviewStateDiffs541(t, "CAS/DeleteIf log", preview.DiffsFrom(mark),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "1", After: "1"},
		StateDiff{Namespace: "ns", Key: "k", Op: "delete", Before: "1", After: ""},
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "2"})

	if _, ok := any(preview).(state.TTLCAS); !ok {
		t.Fatal("PreviewStore should implement state.TTLCAS")
	}
	ttlMark := preview.Mark()
	if ok, err := state.CASWithTTL(ctx, preview, "ns", "k", []byte("2"), []byte("3"), time.Minute); err != nil || !ok {
		t.Fatalf("CASWithTTL = %v, %v", ok, err)
	}
	// 若退化为 CAS+Put 会记录两条；原子路径只能有一条变更。
	assertPreviewStateDiffs541(t, "CASWithTTL log", preview.DiffsFrom(ttlMark),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "2", After: "3"})
	assertPreviewStateDiffs541(t, "CASWithTTL aggregate", preview.Diffs(),
		StateDiff{Namespace: "ns", Key: "k", Op: "set", Before: "", After: "3"})
}

type previewFaultStore struct {
	state.Store
	mu      sync.Mutex
	failKey string
	err     error
}

func (s *previewFaultStore) setFailure(key string) {
	s.mu.Lock()
	s.failKey = key
	s.mu.Unlock()
}

func (s *previewFaultStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	fail := s.failKey != "" && key == s.failKey
	err := s.err
	s.mu.Unlock()
	if fail {
		return nil, err
	}
	return s.Store.Get(ctx, namespace, key)
}

func TestPreviewStoreErrorAndCancellationDoNotRecordPhantomDiffs541(t *testing.T) {
	ctx := t.Context()
	base := &previewFaultStore{Store: state.NewMemory(), err: errors.New("preview base unavailable")}
	preview := NewPreviewStore(base)
	if err := preview.Put(ctx, "ns", "ok", []byte("1")); err != nil {
		t.Fatal(err)
	}
	mark := preview.Mark()
	base.setFailure("broken")
	if err := preview.Put(ctx, "ns", "broken", []byte("x")); err == nil || !strings.Contains(err.Error(), "preview base unavailable") {
		t.Fatalf("Put under base error = %v, want base error", err)
	}
	if ok, err := preview.CAS(ctx, "ns", "broken", nil, []byte("x")); err == nil || ok {
		t.Fatalf("CAS under base error = %v, %v; want error, false", ok, err)
	}
	if err := preview.Delete(ctx, "ns", "broken"); err == nil || !strings.Contains(err.Error(), "preview base unavailable") {
		t.Fatalf("Delete under base error = %v, want base error", err)
	}
	if ok, err := preview.DeleteIf(ctx, "ns", "broken", []byte("x")); err == nil || ok {
		t.Fatalf("DeleteIf under base error = %v, %v; want error, false", ok, err)
	}
	assertPreviewStateDiffs541(t, "failed preview writes must not log", preview.DiffsFrom(mark))
	if got := preview.Mark(); got != mark {
		t.Fatalf("mark after failed writes = %d, want %d", got, mark)
	}
	assertPreviewStateDiffs541(t, "aggregate after failed writes", preview.Diffs(),
		StateDiff{Namespace: "ns", Key: "ok", Op: "set", Before: "", After: "1"})
	base.setFailure("")
	if _, err := preview.Get(ctx, "ns", "broken"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("failed Delete left phantom tombstone/value: %v", err)
	}
	if err := preview.Put(ctx, "ns", "ok", []byte("2")); err != nil {
		t.Fatal(err)
	}
	assertPreviewStateDiffs541(t, "mark remains valid after errors", preview.DiffsFrom(mark),
		StateDiff{Namespace: "ns", Key: "ok", Op: "set", Before: "1", After: "2"})

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	canceledMark := preview.Mark()
	if err := preview.Put(canceled, "ns", "ok", []byte("3")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Put = %v, want context.Canceled", err)
	}
	if ok, err := preview.CAS(canceled, "ns", "ok", []byte("2"), []byte("3")); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("canceled CAS = %v, %v; want context.Canceled, false", ok, err)
	}
	if err := preview.Delete(canceled, "ns", "ok"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Delete = %v, want context.Canceled", err)
	}
	if ok, err := preview.DeleteIf(canceled, "ns", "ok", []byte("2")); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("canceled DeleteIf = %v, %v; want context.Canceled, false", ok, err)
	}
	if _, err := preview.Get(canceled, "ns", "ok"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Get = %v, want context.Canceled", err)
	}
	assertPreviewStateDiffs541(t, "canceled writes must not log", preview.DiffsFrom(canceledMark))
	if got := preview.Mark(); got != canceledMark {
		t.Fatalf("mark after cancellation = %d, want %d", got, canceledMark)
	}
	if got, err := preview.Get(ctx, "ns", "ok"); err != nil || string(got) != "2" {
		t.Fatalf("preview state changed after cancellation = %q, %v", got, err)
	}
}

func TestPreviewStoreConcurrentWritesAndMarksAreOrderedAndRaceFree541(t *testing.T) {
	ctx := t.Context()
	preview := NewPreviewStore(nil)
	const workers = 8
	const perWorker = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := range perWorker {
				key := fmt.Sprintf("k-%d-%d", worker, i)
				if err := preview.Put(ctx, "ns", key, []byte(fmt.Sprintf("%d", i))); err != nil {
					t.Errorf("Put %s: %v", key, err)
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	if got := len(preview.DiffsFrom(0)); got != workers*perWorker {
		t.Fatalf("change log entries = %d, want %d", got, workers*perWorker)
	}
	if got := preview.Mark(); got != workers*perWorker {
		t.Fatalf("mark = %d, want %d", got, workers*perWorker)
	}
	if got := len(preview.Diffs()); got != workers*perWorker {
		t.Fatalf("aggregate diffs = %d, want %d", got, workers*perWorker)
	}

	sharedMark := preview.Mark()
	startShared := make(chan struct{})
	for range workers {
		wg.Go(func() {
			<-startShared
			if err := preview.Put(ctx, "ns", "shared", []byte("v")); err != nil {
				t.Errorf("Put shared: %v", err)
			}
		})
	}
	close(startShared)
	wg.Wait()
	shared := preview.DiffsFrom(sharedMark)
	if len(shared) != workers {
		t.Fatalf("shared change log entries = %d, want %d", len(shared), workers)
	}
	prev := ""
	for i, diff := range shared {
		want := StateDiff{Namespace: "ns", Key: "shared", Op: "set", Before: prev, After: "v"}
		if diff != want {
			t.Fatalf("shared diff[%d] = %+v, want %+v", i, diff, want)
		}
		prev = diff.After
	}
	if got := len(preview.Diffs()); got != workers*perWorker+1 {
		t.Fatalf("aggregate diffs after shared writes = %d, want %d", got, workers*perWorker+1)
	}
}
