package scheduler

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

var (
	t704Start  = time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	t704First  = time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	t704Second = time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC)
	t704Next   = time.Date(2026, 1, 1, 0, 3, 0, 0, time.UTC)
)

func seedBackfillJob704(t *testing.T, st state.Store, ns string, own Ownership, clk *fakeClock) {
	t.Helper()
	clk.Set(t704Start)
	seed := New(
		WithClock(clk.Now),
		WithState(st),
		WithNamespace(ns),
		WithOwnership(own),
		WithMissedPolicy(MissedBackfill),
		WithMaxBackfill(2),
	)
	if err := seed.AddCron("minute", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("seed AddCron: %v", err)
	}
	// 00:01 与 00:02 两个错过触发点到期。
	clk.Set(t704Second.Add(30 * time.Second))
}

func addBackfillJob704(t *testing.T, st state.Store, ns string, own Ownership, clk *fakeClock, fn func(context.Context) error) *Scheduler {
	t.Helper()
	s := New(
		WithClock(clk.Now),
		WithState(st),
		WithNamespace(ns),
		WithOwnership(own),
		WithMissedPolicy(MissedBackfill),
		WithMaxBackfill(2),
		WithHistoryLimit(8),
	)
	if err := s.AddCron("minute", "* * * * *", fn); err != nil {
		t.Fatalf("AddCron: %v", err)
	}
	return s
}

// runDueMode704 分别驱动异步 runDueTask 与同步 RunDue/runDueTaskSync 路径（#704）。
func runDueMode704(t *testing.T, mode string, s *Scheduler, ctx context.Context, now time.Time) ([]*dueTask, error) {
	t.Helper()
	switch mode {
	case "sync":
		return nil, s.RunDue(ctx)
	case "async":
		s.mu.Lock()
		due := s.planDueLocked(now)
		s.mu.Unlock()
		for _, task := range due {
			s.runDueTask(ctx, task, now)
		}
		return due, nil
	default:
		t.Fatalf("unknown mode %q", mode)
		return nil, nil
	}
}

func scheduledHistoryTimes704(t *testing.T, s *Scheduler, name string) []time.Time {
	t.Helper()
	history, ok := s.History(name, 0)
	if !ok {
		t.Fatalf("history %s missing", name)
	}
	var out []time.Time
	for _, rec := range history {
		if !rec.Skipped {
			out = append(out, rec.Scheduled)
		}
	}
	return out
}

func assertScheduledTimes704(t *testing.T, label string, got, want []time.Time) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s scheduled times = %v, want %v", label, got, want)
	}
	for i := range want {
		if !got[i].Equal(want[i]) {
			t.Fatalf("%s scheduled[%d] = %s, want %s (all=%v)", label, i, got[i], want[i], got)
		}
	}
}

func readClaimRaw704(t *testing.T, st state.Store, ns, job string, occ time.Time) ([]byte, bool) {
	t.Helper()
	raw, err := st.Get(context.Background(), ns, schedulerClaimKey(job, occ))
	if errors.Is(err, state.ErrNotFound) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("read claim %s@%s: %v", job, occ, err)
	}
	var rec claimRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode claim %s@%s: %v", job, occ, err)
	}
	if rec.SchemaVersion != schedulerSchemaVersion || rec.Job != job || !rec.Occurrence.Equal(occ) {
		t.Fatalf("unexpected claim record %s@%s: %+v", job, occ, rec)
	}
	return append([]byte(nil), raw...), true
}

func claimOwner704(t *testing.T, raw []byte) (string, uint64, int) {
	t.Helper()
	var rec claimRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode claim: %v", err)
	}
	return rec.Owner, rec.Epoch, rec.Attempts
}

// #704：错过的 backfill 中 handler 在第一个触发点后取消 context；已完成触发点的
// claim/历史必须保留，重试只执行剩余未完成触发点（精确复现 issue 探针）。
func TestSchedulerPartialBackfillCancellationRetriesOnlyPending704(t *testing.T) {
	for _, mode := range []string{"sync", "async"} {
		t.Run(mode, func(t *testing.T) {
			forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
				ns := "cancel704"
				clk := newFakeClock(t704Start)
				own := newTestOwnership("node-a", 1, true)
				seedBackfillJob704(t, env.store, ns, own, clk)

				var calls atomic.Int32
				runCtx, cancel := context.WithCancel(context.Background())
				fn := func(context.Context) error {
					if calls.Add(1) == 1 {
						cancel()
					}
					return nil
				}
				s := addBackfillJob704(t, env.store, ns, own, clk, fn)

				_, err := runDueMode704(t, mode, s, runCtx, clk.Now())
				if mode == "sync" && !errors.Is(err, context.Canceled) {
					t.Fatalf("first RunDue err = %v, want context.Canceled", err)
				}
				if calls.Load() != 1 {
					t.Fatalf("handler calls after partial abort = %d, want 1", calls.Load())
				}
				assertScheduledTimes704(t, "after partial abort", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First})
				st, ok := s.Status("minute")
				if !ok || st.Running || st.Removed || st.Runs != 1 || st.Failures != 0 || !st.Next.Equal(t704Second) {
					t.Fatalf("status after partial abort = %+v ok=%v, want runs=1 next=%s", st, ok, t704Second)
				}
				claim1Raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
				if !ok {
					t.Fatalf("completed occurrence %s claim was released", t704First)
				}
				if _, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second); ok {
					t.Fatalf("pending occurrence %s unexpectedly claimed", t704Second)
				}
				reopened := New(WithClock(clk.Now), WithState(env.reopen()), WithNamespace(ns), WithOwnership(newTestOwnership("node-a", 1, true)))
				if st, ok := reopened.Status("minute"); !ok || st.Runs != 1 || !st.Next.Equal(t704Second) {
					t.Fatalf("reopened status after partial abort = %+v ok=%v", st, ok)
				}
				assertScheduledTimes704(t, "reopened after partial abort", scheduledHistoryTimes704(t, reopened, "minute"), []time.Time{t704First})

				due, err := runDueMode704(t, mode, s, context.Background(), clk.Now())
				if err != nil {
					t.Fatalf("retry RunDue: %v", err)
				}
				if mode == "async" {
					if len(due) != 1 || len(due[0].occurrences) != 1 || !due[0].occurrences[0].Equal(t704Second) {
						t.Fatalf("async retry planned due = %+v, want only %s", due, t704Second)
					}
				}
				if calls.Load() != 2 {
					t.Fatalf("handler calls after retry = %d, want 2 (only pending occurrence)", calls.Load())
				}
				assertScheduledTimes704(t, "after retry", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First, t704Second})
				st, _ = s.Status("minute")
				if st.Running || st.Removed || st.Runs != 2 || st.Failures != 0 || !st.Next.Equal(t704Next) {
					t.Fatalf("status after retry = %+v, want runs=2 next=%s", st, t704Next)
				}
				claim1After, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
				if !ok || !bytes.Equal(claim1After, claim1Raw) {
					t.Fatalf("completed occurrence claim changed/released after retry: ok=%v equal=%v", ok, bytes.Equal(claim1After, claim1Raw))
				}
				if raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second); !ok {
					t.Fatalf("retried occurrence %s claim missing", t704Second)
				} else if owner, epoch, _ := claimOwner704(t, raw); owner != "node-a" || epoch != 1 {
					t.Fatalf("retried occurrence claim owner=%s epoch=%d, want node-a/1", owner, epoch)
				}
				persisted := New(WithClock(clk.Now), WithState(env.reopen()), WithNamespace(ns), WithOwnership(newTestOwnership("node-a", 1, true)))
				if st, ok := persisted.Status("minute"); !ok || st.Runs != 2 || !st.Next.Equal(t704Next) {
					t.Fatalf("persisted status after retry = %+v ok=%v", st, ok)
				}
				assertScheduledTimes704(t, "persisted after retry", scheduledHistoryTimes704(t, persisted, "minute"), []time.Time{t704First, t704Second})

				if _, err := runDueMode704(t, mode, s, context.Background(), clk.Now()); err != nil {
					t.Fatalf("idempotent follow-up RunDue: %v", err)
				}
				if calls.Load() != 2 {
					t.Fatalf("handler calls after idempotent follow-up = %d, want 2", calls.Load())
				}
				assertScheduledTimes704(t, "after follow-up", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First, t704Second})
			})
		})
	}
}

func TestSchedulerPartialBackfillClaimAndOwnership704(t *testing.T) {
	for _, mode := range []string{"sync", "async"} {
		t.Run(mode, func(t *testing.T) {
			forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
				t.Run("second-claim-error", func(t *testing.T) {
					ns := "claimerr704"
					clk := newFakeClock(t704Start)
					own := newTestOwnership("node-a", 1, true)
					seedBackfillJob704(t, env.store, ns, own, clk)
					fault := &faultSchedulerStore{Store: env.store}
					var calls atomic.Int32
					s := addBackfillJob704(t, fault, ns, own, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					claimErr := errors.New("injected second occurrence claim failure")
					var hits atomic.Int32
					fault.setFail(func(namespace, key, op string) error {
						if op == "cas" && namespace == ns && key == schedulerClaimKey("minute", t704Second) {
							hits.Add(1)
							return claimErr
						}
						return nil
					})
					_, err := runDueMode704(t, mode, s, context.Background(), clk.Now())
					if mode == "sync" && !errors.Is(err, claimErr) {
						t.Fatalf("RunDue claim error = %v, want injected error", err)
					}
					if hits.Load() != 1 {
						t.Fatalf("injected claim error hits = %d, want 1", hits.Load())
					}
					if calls.Load() != 1 {
						t.Fatalf("handler calls after second claim error = %d, want 1", calls.Load())
					}
					assertScheduledTimes704(t, "after claim error", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First})
					st, _ := s.Status("minute")
					if st.Running || st.Removed || st.Runs != 1 || !st.Next.Equal(t704Second) {
						t.Fatalf("status after claim error = %+v", st)
					}
					claim1Raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok {
						t.Fatalf("completed claim missing after second claim error")
					}
					if _, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second); ok {
						t.Fatalf("failed claim left claim record for %s", t704Second)
					}

					fault.setFail(nil)
					clk.Set(t704Second.Add(30 * time.Second))
					ownB := newTestOwnership("node-b", 2, true)
					restarted := addBackfillJob704(t, env.reopen(), ns, ownB, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					if _, err := runDueMode704(t, mode, restarted, context.Background(), clk.Now()); err != nil {
						t.Fatalf("retry after claim error: %v", err)
					}
					if calls.Load() != 2 {
						t.Fatalf("handler calls after claim-error retry = %d, want 2", calls.Load())
					}
					assertScheduledTimes704(t, "after claim-error retry", scheduledHistoryTimes704(t, restarted, "minute"), []time.Time{t704First, t704Second})
					st, _ = restarted.Status("minute")
					if st.Runs != 2 || !st.Next.Equal(t704Next) {
						t.Fatalf("status after claim-error retry = %+v", st)
					}
					claim1After, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok || !bytes.Equal(claim1After, claim1Raw) {
						t.Fatalf("completed claim mutated after claim-error retry")
					}
					raw2, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second)
					if !ok {
						t.Fatalf("retried claim missing for %s", t704Second)
					}
					if owner, epoch, _ := claimOwner704(t, raw2); owner != "node-b" || epoch != 2 {
						t.Fatalf("retried claim owner=%s epoch=%d, want node-b/2", owner, epoch)
					}
				})

				t.Run("ownership-loss-between", func(t *testing.T) {
					ns := "ownloss704"
					clk := newFakeClock(t704Start)
					own := newTestOwnership("node-a", 1, true)
					seedBackfillJob704(t, env.store, ns, own, clk)
					hook := &hookSchedulerStore{Store: env.store}
					var calls atomic.Int32
					s := addBackfillJob704(t, hook, ns, own, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					var fired atomic.Bool
					hook.setHook(func(op, namespace, key string) {
						if op == "cas" && namespace == ns && key == schedulerJobKey("minute") && fired.CompareAndSwap(false, true) {
							own.Set("node-b", 2, false)
						}
					})
					if _, err := runDueMode704(t, mode, s, context.Background(), clk.Now()); err != nil {
						t.Fatalf("RunDue ownership loss = %v, want nil", err)
					}
					if calls.Load() != 1 {
						t.Fatalf("handler calls after ownership loss = %d, want 1", calls.Load())
					}
					assertScheduledTimes704(t, "after ownership loss", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First})
					if st, _ := s.Status("minute"); st.Runs != 1 || st.Removed || !st.Next.Equal(t704Second) {
						t.Fatalf("status after ownership loss = %+v", st)
					}
					claim1Raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok {
						t.Fatalf("completed claim missing after ownership loss")
					}
					if _, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second); ok {
						t.Fatalf("unclaimed occurrence %s has claim after ownership loss", t704Second)
					}

					hook.setHook(nil)
					ownB := newTestOwnership("node-b", 2, true)
					restarted := addBackfillJob704(t, env.reopen(), ns, ownB, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					if _, err := runDueMode704(t, mode, restarted, context.Background(), clk.Now()); err != nil {
						t.Fatalf("new owner retry after ownership loss: %v", err)
					}
					if calls.Load() != 2 {
						t.Fatalf("handler calls after ownership-loss retry = %d, want 2", calls.Load())
					}
					assertScheduledTimes704(t, "after ownership-loss retry", scheduledHistoryTimes704(t, restarted, "minute"), []time.Time{t704First, t704Second})
					if st, _ := restarted.Status("minute"); st.Runs != 2 || !st.Next.Equal(t704Next) {
						t.Fatalf("status after ownership-loss retry = %+v", st)
					}
					claim1After, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok || !bytes.Equal(claim1After, claim1Raw) {
						t.Fatalf("completed claim mutated after ownership-loss retry")
					}
					raw2, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second)
					if !ok {
						t.Fatalf("new owner claim missing for %s", t704Second)
					}
					if owner, epoch, _ := claimOwner704(t, raw2); owner != "node-b" || epoch != 2 {
						t.Fatalf("new owner claim owner=%s epoch=%d, want node-b/2", owner, epoch)
					}
				})

				t.Run("ownership-loss-after-second-claim", func(t *testing.T) {
					ns := "ownlossclaim704"
					clk := newFakeClock(t704Start)
					own := newTestOwnership("node-a", 1, true)
					seedBackfillJob704(t, env.store, ns, own, clk)
					hook := &hookSchedulerStore{Store: env.store}
					var calls atomic.Int32
					s := addBackfillJob704(t, hook, ns, own, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					hook.setHook(func(op, namespace, key string) {
						if op == "cas" && namespace == ns && key == schedulerClaimKey("minute", t704Second) {
							own.Set("node-b", 2, false)
						}
					})
					if _, err := runDueMode704(t, mode, s, context.Background(), clk.Now()); err != nil {
						t.Fatalf("RunDue post-claim ownership loss = %v, want nil", err)
					}
					if calls.Load() != 1 {
						t.Fatalf("handler calls after post-claim ownership loss = %d, want 1", calls.Load())
					}
					assertScheduledTimes704(t, "after post-claim ownership loss", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First})
					if st, _ := s.Status("minute"); st.Runs != 1 || !st.Next.Equal(t704Second) {
						t.Fatalf("status after post-claim ownership loss = %+v", st)
					}
					claim1Raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok {
						t.Fatalf("completed claim missing after post-claim ownership loss")
					}
					raw2, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second)
					if !ok {
						t.Fatalf("uncommitted claim %s should remain fenced under old owner", t704Second)
					}
					if owner, epoch, attempts := claimOwner704(t, raw2); owner != "node-a" || epoch != 1 || attempts != 1 {
						t.Fatalf("old uncommitted claim owner=%s epoch=%d attempts=%d, want node-a/1/1", owner, epoch, attempts)
					}

					hook.setHook(nil)
					ownB := newTestOwnership("node-b", 2, true)
					restarted := addBackfillJob704(t, env.reopen(), ns, ownB, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					if _, err := runDueMode704(t, mode, restarted, context.Background(), clk.Now()); err != nil {
						t.Fatalf("new owner retry after post-claim ownership loss: %v", err)
					}
					if calls.Load() != 2 {
						t.Fatalf("handler calls after post-claim retry = %d, want 2", calls.Load())
					}
					assertScheduledTimes704(t, "after post-claim retry", scheduledHistoryTimes704(t, restarted, "minute"), []time.Time{t704First, t704Second})
					if st, _ := restarted.Status("minute"); st.Runs != 2 || !st.Next.Equal(t704Next) {
						t.Fatalf("status after post-claim retry = %+v", st)
					}
					claim1After, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok || !bytes.Equal(claim1After, claim1Raw) {
						t.Fatalf("completed claim mutated after post-claim ownership-loss retry")
					}
					raw2After, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second)
					if !ok {
						t.Fatalf("retried claim missing for %s", t704Second)
					}
					if owner, epoch, attempts := claimOwner704(t, raw2After); owner != "node-b" || epoch != 2 || attempts != 2 {
						t.Fatalf("reclaimed claim owner=%s epoch=%d attempts=%d, want node-b/2/2", owner, epoch, attempts)
					}
				})
			})
		})
	}
}

func TestSchedulerPartialBackfillRecordAndFinalize704(t *testing.T) {
	for _, mode := range []string{"sync", "async"} {
		t.Run(mode, func(t *testing.T) {
			forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
				t.Run("record-error-second", func(t *testing.T) {
					ns := "recerr704"
					clk := newFakeClock(t704Start)
					own := newTestOwnership("node-a", 1, true)
					seedBackfillJob704(t, env.store, ns, own, clk)
					fault := &faultSchedulerStore{Store: env.store}
					var calls, jobCAS atomic.Int32
					s := addBackfillJob704(t, fault, ns, own, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					recordErr := errors.New("injected second recordOccurrence failure")
					fault.setFail(func(namespace, key, op string) error {
						if op == "cas" && namespace == ns && key == schedulerJobKey("minute") {
							if jobCAS.Add(1) == 2 {
								return recordErr
							}
						}
						return nil
					})
					_, err := runDueMode704(t, mode, s, context.Background(), clk.Now())
					if mode == "sync" && !errors.Is(err, recordErr) {
						t.Fatalf("RunDue record error = %v, want injected error", err)
					}
					if jobCAS.Load() != 2 {
						t.Fatalf("recordOccurrence CAS attempts = %d, want 2", jobCAS.Load())
					}
					if calls.Load() != 2 {
						t.Fatalf("handler calls on failed second commit = %d, want 2 (at-least-once incomplete occurrence)", calls.Load())
					}
					assertScheduledTimes704(t, "after record error", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First})
					if st, _ := s.Status("minute"); st.Runs != 1 || st.Failures != 0 || !st.Next.Equal(t704Second) {
						t.Fatalf("status after record error = %+v", st)
					}
					claim1Raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok {
						t.Fatalf("completed claim missing after second recordOccurrence failure")
					}
					if _, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second); ok {
						t.Fatalf("uncommitted claim %s was not released after recordOccurrence failure", t704Second)
					}

					fault.setFail(nil)
					if _, err := runDueMode704(t, mode, s, context.Background(), clk.Now()); err != nil {
						t.Fatalf("retry after record error: %v", err)
					}
					if calls.Load() != 3 {
						t.Fatalf("handler calls after record-error retry = %d, want 3 (only second occurrence re-run)", calls.Load())
					}
					assertScheduledTimes704(t, "after record-error retry", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First, t704Second})
					if st, _ := s.Status("minute"); st.Runs != 2 || st.Failures != 0 || !st.Next.Equal(t704Next) {
						t.Fatalf("status after record-error retry = %+v", st)
					}
					claim1After, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok || !bytes.Equal(claim1After, claim1Raw) {
						t.Fatalf("completed claim mutated after record-error retry")
					}
					if raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second); !ok {
						t.Fatalf("retried claim missing for %s", t704Second)
					} else if owner, epoch, _ := claimOwner704(t, raw); owner != "node-a" || epoch != 1 {
						t.Fatalf("retried claim owner=%s epoch=%d, want node-a/1", owner, epoch)
					}
				})

				t.Run("finalize-error", func(t *testing.T) {
					ns := "final704"
					clk := newFakeClock(t704Start)
					own := newTestOwnership("node-a", 1, true)
					seedBackfillJob704(t, env.store, ns, own, clk)
					fault := &faultSchedulerStore{Store: env.store}
					var calls, jobCAS atomic.Int32
					s := addBackfillJob704(t, fault, ns, own, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					finalizeErr := errors.New("injected finalize persist failure")
					fault.setFail(func(namespace, key, op string) error {
						if op == "cas" && namespace == ns && key == schedulerJobKey("minute") {
							if jobCAS.Add(1) == 3 {
								return finalizeErr
							}
						}
						return nil
					})
					_, err := runDueMode704(t, mode, s, context.Background(), clk.Now())
					if mode == "sync" && !errors.Is(err, finalizeErr) {
						t.Fatalf("RunDue finalize error = %v, want injected error", err)
					}
					if jobCAS.Load() != 3 {
						t.Fatalf("job CAS attempts on finalize failure = %d, want 3", jobCAS.Load())
					}
					if calls.Load() != 2 {
						t.Fatalf("handler calls on finalize failure = %d, want 2", calls.Load())
					}
					assertScheduledTimes704(t, "after finalize error", scheduledHistoryTimes704(t, s, "minute"), []time.Time{t704First, t704Second})
					if st, _ := s.Status("minute"); st.Running || st.Removed || st.Runs != 2 || st.Failures != 0 || !st.Next.Equal(t704Second) {
						t.Fatalf("status after finalize error = %+v", st)
					}
					claim1Raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok {
						t.Fatalf("completed claim %s released on finalize failure", t704First)
					}
					claim2Raw, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second)
					if !ok {
						t.Fatalf("completed claim %s released on finalize failure", t704Second)
					}
					persistedStore := env.reopen()
					rawJob, err := persistedStore.Get(context.Background(), ns, schedulerJobKey("minute"))
					if err != nil {
						t.Fatalf("read persisted job after finalize failure: %v", err)
					}
					var persistedRec persistedSchedulerJob
					if err := jsonx.Unmarshal(rawJob, &persistedRec); err != nil {
						t.Fatalf("decode persisted job: %v", err)
					}
					if !persistedRec.FinalizePending || len(persistedRec.PendingOccurrences) != 0 {
						t.Fatalf("persisted progress after finalize failure = finalizePending:%v pending:%v, want finalizePending only",
							persistedRec.FinalizePending, persistedRec.PendingOccurrences)
					}
					reopened := New(WithClock(clk.Now), WithState(persistedStore), WithNamespace(ns), WithOwnership(newTestOwnership("node-a", 1, true)))
					if st, ok := reopened.Status("minute"); !ok || st.Runs != 2 || !st.Next.Equal(t704Second) {
						t.Fatalf("reopened status after finalize failure = %+v ok=%v", st, ok)
					}
					assertScheduledTimes704(t, "reopened after finalize failure", scheduledHistoryTimes704(t, reopened, "minute"), []time.Time{t704First, t704Second})

					fault.setFail(nil)
					ownB := newTestOwnership("node-b", 2, true)
					restarted := addBackfillJob704(t, env.reopen(), ns, ownB, clk, func(context.Context) error {
						calls.Add(1)
						return nil
					})
					if _, err := runDueMode704(t, mode, restarted, context.Background(), clk.Now()); err != nil {
						t.Fatalf("retry finalize after fault clear: %v", err)
					}
					if calls.Load() != 2 {
						t.Fatalf("handler calls after finalize retry = %d, want 2 (no re-execution)", calls.Load())
					}
					assertScheduledTimes704(t, "after finalize retry", scheduledHistoryTimes704(t, restarted, "minute"), []time.Time{t704First, t704Second})
					if st, _ := restarted.Status("minute"); st.Running || st.Removed || st.Runs != 2 || st.Failures != 0 || !st.Next.Equal(t704Next) {
						t.Fatalf("status after finalize retry = %+v, want runs=2 next=%s", st, t704Next)
					}
					claim1After, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704First)
					if !ok || !bytes.Equal(claim1After, claim1Raw) {
						t.Fatalf("completed claim %s mutated by finalize retry", t704First)
					}
					claim2After, ok := readClaimRaw704(t, env.reopen(), ns, "minute", t704Second)
					if !ok || !bytes.Equal(claim2After, claim2Raw) {
						t.Fatalf("completed claim %s mutated by finalize retry", t704Second)
					}
					finalStore := env.reopen()
					rawFinal, err := finalStore.Get(context.Background(), ns, schedulerJobKey("minute"))
					if err != nil {
						t.Fatalf("read persisted final job: %v", err)
					}
					var finalRec persistedSchedulerJob
					if err := jsonx.Unmarshal(rawFinal, &finalRec); err != nil {
						t.Fatalf("decode final persisted job: %v", err)
					}
					if finalRec.FinalizePending || len(finalRec.PendingOccurrences) != 0 || finalRec.Runs != 2 || !finalRec.Next.Equal(t704Next) {
						t.Fatalf("final persisted record = finalizePending:%v pending:%v runs:%d next:%s, want cleared/runs=2/next=%s",
							finalRec.FinalizePending, finalRec.PendingOccurrences, finalRec.Runs, finalRec.Next, t704Next)
					}
					reopenedFinal := New(WithClock(clk.Now), WithState(finalStore), WithNamespace(ns))
					if st, ok := reopenedFinal.Status("minute"); !ok || st.Runs != 2 || !st.Next.Equal(t704Next) {
						t.Fatalf("reopened final status = %+v ok=%v", st, ok)
					}
					assertScheduledTimes704(t, "reopened final", scheduledHistoryTimes704(t, reopenedFinal, "minute"), []time.Time{t704First, t704Second})
				})
			})
		})
	}
}
