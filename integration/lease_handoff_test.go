package integration

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/filelease"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type handoffEffect struct {
	node  string
	text  string
	epoch uint64
	key   string
}

// TestAccountManagerFileLeaseHandoffRealStateOutbox exercises the real
// file lease backend, AccountManager takeover/drain, SQLite state and file
// outbox/WAL spool with stale owner rejection and epoch-scoped dedup.
func TestAccountManagerFileLeaseHandoffRealStateOutbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	leaseDir := filepath.Join(dir, "leases")
	spoolDir := filepath.Join(dir, "spool")
	outboxDir := filepath.Join(dir, "outbox")
	statePath := filepath.Join(dir, "state.db")

	leaseA, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "node-a"})
	if err != nil {
		t.Fatalf("filelease.Open A: %v", err)
	}
	t.Cleanup(func() { _ = leaseA.Close() })
	leaseB, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "node-b"})
	if err != nil {
		t.Fatalf("filelease.Open B: %v", err)
	}
	t.Cleanup(func() { _ = leaseB.Close() })

	w, err := wal.Open(spoolDir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	obs := newObservingSpool(w)

	st, err := sqlitestore.Open(sqlitestore.Config{Path: statePath})
	if err != nil {
		t.Fatalf("sqlitestore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	scopedState := state.Scoped(st, testAccount.Key())

	dedup := state.NewMemoryDedup()
	codec := pipelineCodec{account: testAccount}
	sent := make(chan handoffEffect, 8)
	var (
		mu        sync.Mutex
		rtByNode  = map[string]*runtime.Runtime{}
		srcByNode = map[string]*mock.Source{}
		boxByNode = map[string]*fileoutbox.Outbox{}
	)

	factory := func(node string) func(identity.AccountRef) (*runtime.Runtime, error) {
		return func(ref identity.AccountRef) (*runtime.Runtime, error) {
			src := mock.NewSource(ref)
			eng := engine.New()
			eng.OnCommand(event.KindGroupMessage, "ping").
				ID("handoff/" + node + "/ping").
				Handle(func(c *engine.Context) error {
					key := "node:" + node + ":" + c.Event().DedupKey
					if err := scopedState.Put(ctx, "handoff", key, []byte("written")); err != nil {
						return err
					}
					raw, err := scopedState.Get(ctx, "handoff", "count")
					count := 0
					if err == nil {
						count, _ = strconv.Atoi(string(raw))
					} else if !errors.Is(err, state.ErrNotFound) {
						return err
					}
					if err := scopedState.Put(ctx, "handoff", "count", []byte(strconv.Itoa(count+1))); err != nil {
						return err
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong:" + c.Event().DedupKey})
				})
			box, err := fileoutbox.Open(ctx, fileoutbox.Config{
				Dir:         outboxDir,
				Workers:     1,
				MaxAttempts: 2,
				RetryDelay:  time.Millisecond,
				Send: func(ctx context.Context, e effect.Effect) error {
					cmd, err := codec.Encode(e)
					if err != nil {
						return err
					}
					var payload struct {
						Text string `json:"text"`
					}
					if err := jsonx.Unmarshal(cmd.Payload, &payload); err != nil {
						return err
					}
					sent <- handoffEffect{node: node, text: payload.Text, epoch: e.Epoch, key: e.DedupKey}
					return nil
				},
			})
			if err != nil {
				return nil, err
			}
			rt, err := runtime.New(runtime.Config{
				Account:     ref,
				Sources:     []transport.Source{src},
				Codec:       codec,
				Spool:       obs,
				Outbox:      box,
				CloseOutbox: true,
				Handler:     eng,
				Dedup:       dedup,
			})
			if err != nil {
				_ = box.Close(ctx)
				return nil, err
			}
			mu.Lock()
			rtByNode[node] = rt
			srcByNode[node] = src
			boxByNode[node] = box
			mu.Unlock()
			return rt, nil
		}
	}

	mgrA, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leaseA,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime:    factory("node-a"),
	})
	if err != nil {
		t.Fatalf("NewAccountManager A: %v", err)
	}
	mgrB, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leaseB,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime:    factory("node-b"),
	})
	if err != nil {
		t.Fatalf("NewAccountManager B: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = mgrA.Stop(stopCtx)
		_ = mgrB.Stop(stopCtx)
	})
	accounts := []identity.AccountRef{testAccount}
	if err := mgrA.Start(ctx, accounts); err != nil {
		t.Fatalf("mgrA.Start: %v", err)
	}
	statusA := mgrA.Status()
	if len(statusA) != 1 || !statusA[0].Owned || statusA[0].Epoch != 1 || !statusA[0].Ready {
		t.Fatalf("A status = %+v, want owned epoch=1 ready", statusA)
	}

	// Processing on node A: real WAL commit + file outbox send + SQLite state.
	srcA := srcByNode["node-a"]
	if !srcA.Push(deliveryJSON("a-1", "chat-a", "/ping")) {
		t.Fatal("Push a-1 failed")
	}
	gotA := recvWithin(t, sent, "node A effect")
	if gotA.node != "node-a" || gotA.text != "pong:a-1" || gotA.epoch != 1 {
		t.Fatalf("node A effect = %+v, want node-a pong:a-1 epoch=1", gotA)
	}
	if receipt := recvWithin(t, obs.committed, "a-1 commit"); receipt != "a-1" {
		t.Fatalf("committed receipt = %q, want a-1", receipt)
	}
	if raw, err := scopedState.Get(ctx, "handoff", "count"); err != nil || string(raw) != "1" {
		t.Fatalf("state count after A = %q, %v", raw, err)
	}

	// Node B cannot acquire while A holds the real file lease.
	if err := mgrB.Start(ctx, accounts); err != nil {
		t.Fatalf("mgrB.Start while held: %v", err)
	}
	if got := mgrB.Accounts(); len(got) != 0 {
		t.Fatalf("B acquired while A held lease: %+v", got)
	}

	// Planned drain: A releases lease; B can then acquire epoch 2.
	drainRes, err := mgrA.Drain(ctx, testAccount)
	if err != nil {
		t.Fatalf("mgrA.Drain: %v", err)
	}
	if drainRes.Phase != runtime.DrainPhaseStopped || drainRes.Epoch != 1 || drainRes.NextEpoch != 2 ||
		drainRes.Reason != lease.ReasonDrained || drainRes.SpoolPending != 0 || drainRes.OutboxPending != 0 {
		t.Fatalf("drain result = %+v", drainRes)
	}
	if got := mgrA.Accounts(); len(got) != 0 {
		t.Fatalf("A still owns after drain: %+v", got)
	}

	// Stale owner: old runtime and closed outbox refuse writes; stale lease
	// renew/release are rejected by the real file lease backend.
	oldRTA := rtByNode["node-a"]
	if oldRTA == nil || oldRTA.Ready() {
		t.Fatalf("old runtime missing or still ready: %v", oldRTA)
	}
	if err := oldRTA.Emit(ctx, effect.Effect{ID: "stale", DedupKey: "stale", ShardKey: "s", Action: effect.ActionSend, Chat: event.Chat{ID: "c"}}); !errors.Is(err, runtime.ErrNotActive) {
		t.Fatalf("stale runtime Emit = %v, want ErrNotActive", err)
	}
	if err := boxByNode["node-a"].Enqueue(ctx, effect.Effect{ID: "stale", DedupKey: "stale", ShardKey: "s", Action: effect.ActionSend, Chat: event.Chat{ID: "c"}}); !errors.Is(err, fileoutbox.ErrClosed) {
		t.Fatalf("stale outbox Enqueue = %v, want ErrClosed", err)
	}
	staleLease := lease.Lease{Key: "account/" + testAccount.Key(), Owner: "node-a", Epoch: 1, Expires: time.Now().Add(time.Minute)}
	if err := leaseA.Renew(ctx, staleLease); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale lease Renew = %v, want ErrStale", err)
	}
	if err := leaseA.Release(ctx, staleLease); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale lease Release = %v, want ErrStale", err)
	}

	// Node B takes over and gets epoch 2.
	if err := mgrB.Reconcile(ctx, accounts); err != nil {
		t.Fatalf("mgrB.Reconcile: %v", err)
	}
	statusB := mgrB.Status()
	if len(statusB) != 1 || !statusB[0].Owned || statusB[0].Epoch != 2 {
		t.Fatalf("B status after takeover = %+v, want owned epoch=2", statusB)
	}
	// A previous-epoch claim for receipt r-stale must not suppress B (epoch 2).
	if ok, err := dedup.Claim(ctx, state.ClaimKey("r-stale", 1), time.Minute); err != nil || !ok {
		t.Fatalf("seed stale epoch claim = %v/%v, want true/nil", ok, err)
	}
	srcB := srcByNode["node-b"]
	if !srcB.Push(deliveryJSON("r-stale", "chat-b", "/ping")) {
		t.Fatal("Push r-stale failed")
	}
	gotB := recvWithin(t, sent, "node B effect")
	if gotB.node != "node-b" || gotB.text != "pong:r-stale" || gotB.epoch != 2 {
		t.Fatalf("node B effect = %+v, want node-b pong:r-stale epoch=2", gotB)
	}
	if receipt := recvWithin(t, obs.committed, "r-stale commit"); receipt != "r-stale" {
		t.Fatalf("committed receipt = %q, want r-stale", receipt)
	}
	if raw, err := scopedState.Get(ctx, "handoff", "count"); err != nil || string(raw) != "2" {
		t.Fatalf("state count after B = %q, %v", raw, err)
	}
	if raw, err := scopedState.Get(ctx, "handoff", "node:node-b:r-stale"); err != nil || string(raw) != "written" {
		t.Fatalf("state node-b key = %q, %v", raw, err)
	}

	// Verify persistence in the real SQLite backend after closing it.
	if err := st.Close(); err != nil {
		t.Fatalf("sqlitestore.Close: %v", err)
	}
	reopened, err := sqlitestore.Open(sqlitestore.Config{Path: statePath})
	if err != nil {
		t.Fatalf("sqlitestore reopen: %v", err)
	}
	defer reopened.Close()
	reopenedScoped := state.Scoped(reopened, testAccount.Key())
	if raw, err := reopenedScoped.Get(ctx, "handoff", "count"); err != nil || string(raw) != "2" {
		t.Fatalf("reopened state count = %q, %v, want 2", raw, err)
	}
	if raw, err := reopenedScoped.Get(ctx, "handoff", "node:node-a:a-1"); err != nil || string(raw) != "written" {
		t.Fatalf("reopened state node-a key = %q, %v", raw, err)
	}
}

// TestAccountManagerDrainIncompleteRetainsLease verifies an interrupted
// handover keeps the real file lease and runtime in draining phase; retrying
// after the handler unblocks completes and frees the lease for epoch 2.
func TestAccountManagerDrainIncompleteRetainsLease(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	leaseDir := filepath.Join(dir, "leases")
	leaseA, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "node-a"})
	if err != nil {
		t.Fatalf("filelease.Open A: %v", err)
	}
	t.Cleanup(func() { _ = leaseA.Close() })
	leaseB, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "node-b"})
	if err != nil {
		t.Fatalf("filelease.Open B: %v", err)
	}
	t.Cleanup(func() { _ = leaseB.Close() })

	w, err := wal.Open(filepath.Join(dir, "spool"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	obs := newObservingSpool(w)

	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	src := newCancelSignalSource(testAccount)
	rt, err := runtime.New(runtime.Config{
		Account: testAccount,
		Sources: []transport.Source{src},
		Codec:   pipelineCodec{account: testAccount},
		Spool:   obs,
		Handler: runtime.HandlerFunc(func(ctx context.Context, e event.Event) error {
			close(handlerStarted)
			<-releaseHandler
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leaseA,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime:    func(identity.AccountRef) (*runtime.Runtime, error) { return rt, nil },
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = releaseHandlerOnce(releaseHandler)
		_ = mgr.Stop(stopCtx)
	})

	if err := mgr.Start(ctx, []identity.AccountRef{testAccount}); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	if !src.Push(deliveryJSON("r-block", "chat-block", "/ping")) {
		t.Fatal("Push r-block failed")
	}
	recvWithin(t, handlerStarted, "handler start")
	recvWithin(t, src.waiting, "source waiting for next delivery")

	drainCtx, cancelDrain := context.WithCancel(ctx)
	done := make(chan struct {
		res runtime.DrainResult
		err error
	}, 1)
	go func() {
		res, err := mgr.Drain(drainCtx, testAccount)
		done <- struct {
			res runtime.DrainResult
			err error
		}{res, err}
	}()
	// Wait until Drain canceled the source intake, then cancel the drain
	// context while the handler is still blocked.
	recvWithin(t, src.canceled, "source intake cancellation")
	cancelDrain()
	out := recvWithin(t, done, "incomplete drain")
	if !errors.Is(out.err, runtime.ErrDrainIncomplete) || !errors.Is(out.err, context.Canceled) {
		t.Fatalf("Drain error = %v, want ErrDrainIncomplete + context.Canceled", out.err)
	}
	var incomplete *runtime.DrainIncompleteError
	if !errors.As(out.err, &incomplete) || incomplete.Stage == "" {
		t.Fatalf("Drain error detail = %#v, want non-empty stage", out.err)
	}
	if out.res.Phase != runtime.DrainPhaseDraining || rt.DrainPhase() != runtime.DrainPhaseDraining {
		t.Fatalf("drain phase = %s/%s, want draining", out.res.Phase, rt.DrainPhase())
	}
	// Lease must still be held: node B cannot acquire until retry succeeds.
	if _, err := leaseB.Acquire(ctx, "account/"+testAccount.Key(), time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("B acquire during incomplete drain = %v, want ErrHeld", err)
	}

	close(releaseHandler)
	retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
	defer retryCancel()
	retry, err := mgr.Drain(retryCtx, testAccount)
	if err != nil {
		t.Fatalf("Drain retry: %v", err)
	}
	if retry.Phase != runtime.DrainPhaseStopped {
		t.Fatalf("retry phase = %s, want stopped", retry.Phase)
	}
	if got := recvWithin(t, obs.committed, "r-block commit"); got != "r-block" {
		t.Fatalf("committed receipt = %q, want r-block", got)
	}
	lB, err := leaseB.Acquire(ctx, "account/"+testAccount.Key(), time.Minute)
	if err != nil {
		t.Fatalf("B acquire after drain: %v", err)
	}
	if lB.Epoch != 2 {
		t.Fatalf("B epoch = %d, want 2", lB.Epoch)
	}
	if err := leaseB.Release(ctx, lB); err != nil {
		t.Fatalf("leaseB.Release: %v", err)
	}
}

func releaseHandlerOnce(release chan struct{}) error {
	defer func() { _ = recover() }()
	close(release)
	return nil
}

// cancelSignalSource exposes a deterministic signal when Recv observes
// context cancellation (used by Drain to stop intake).
type cancelSignalSource struct {
	*mock.Source
	canceled    chan struct{}
	waiting     chan struct{}
	once        sync.Once
	waitingOnce sync.Once
	calls       atomic.Int32
}

// TestAccountManagerMemoryLeaseHandoff checks the same drain/handoff fencing
// with the real in-memory lease backend: drain releases the key, the next
// owner receives epoch 2, stale runtime/outbox/lease references are rejected.
func TestAccountManagerMemoryLeaseHandoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "spool"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	obs := newObservingSpool(w)
	outboxDir := filepath.Join(dir, "outbox")
	sink := newRecordingSink(8)
	codec := pipelineCodec{account: testAccount}

	makeFactory := func() func(identity.AccountRef) (*runtime.Runtime, error) {
		return func(ref identity.AccountRef) (*runtime.Runtime, error) {
			box, err := fileoutbox.Open(ctx, fileoutbox.Config{
				Dir: outboxDir, Workers: 1, MaxAttempts: 1,
				Send: func(ctx context.Context, e effect.Effect) error {
					cmd, err := codec.Encode(e)
					if err != nil {
						return err
					}
					_, err = sink.Send(ctx, cmd)
					return err
				},
			})
			if err != nil {
				return nil, err
			}
			rt, err := runtime.New(runtime.Config{
				Account:     ref,
				Sources:     []transport.Source{mock.NewSource(ref)},
				Codec:       codec,
				Spool:       obs,
				Outbox:      box,
				CloseOutbox: true,
				Handler:     newPingEngine(),
			})
			if err != nil {
				_ = box.Close(ctx)
				return nil, err
			}
			return rt, nil
		}
	}
	mgrA, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: makeFactory(),
	})
	if err != nil {
		t.Fatalf("NewAccountManager A: %v", err)
	}
	if err := mgrA.Start(ctx, []identity.AccountRef{testAccount}); err != nil {
		t.Fatalf("mgrA.Start: %v", err)
	}
	stA := mgrA.Status()
	if len(stA) != 1 || !stA[0].Owned || stA[0].Epoch != 1 {
		t.Fatalf("A status = %+v, want owned epoch1", stA)
	}
	drainRes, err := mgrA.Drain(ctx, testAccount)
	if err != nil {
		t.Fatalf("mgrA.Drain: %v", err)
	}
	if drainRes.Phase != runtime.DrainPhaseStopped || drainRes.Epoch != 1 || drainRes.NextEpoch != 2 {
		t.Fatalf("drain result = %+v", drainRes)
	}

	mgrB, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: makeFactory(),
	})
	if err != nil {
		t.Fatalf("NewAccountManager B: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = mgrB.Stop(stopCtx)
	})
	if err := mgrB.Start(ctx, []identity.AccountRef{testAccount}); err != nil {
		t.Fatalf("mgrB.Start: %v", err)
	}
	stB := mgrB.Status()
	if len(stB) != 1 || !stB[0].Owned || stB[0].Epoch != 2 {
		t.Fatalf("B status = %+v, want owned epoch2", stB)
	}
	stale := lease.Lease{Key: "account/" + testAccount.Key(), Owner: "stale-owner", Epoch: 1, Expires: time.Now().Add(time.Minute)}
	if err := leases.Renew(ctx, stale); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale memory lease Renew = %v, want ErrStale", err)
	}
	if err := leases.Release(ctx, stale); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale memory lease Release = %v, want ErrStale", err)
	}
}

func newCancelSignalSource(ref identity.AccountRef) *cancelSignalSource {
	return &cancelSignalSource{
		Source:   mock.NewSource(ref),
		canceled: make(chan struct{}),
		waiting:  make(chan struct{}),
	}
}

func (s *cancelSignalSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	if s.calls.Add(1) == 2 {
		s.waitingOnce.Do(func() { close(s.waiting) })
	}
	d, err := s.Source.Recv(ctx)
	if ctx.Err() != nil {
		s.once.Do(func() { close(s.canceled) })
	}
	return d, err
}
