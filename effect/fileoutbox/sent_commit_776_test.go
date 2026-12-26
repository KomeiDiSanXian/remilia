package fileoutbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// fileSentStore776 是跨 runtime 实例持久化 Seen/Mark 的测试 SentStore，
// 用于模拟进程重启后仍保留的发送去重标记（#776）。
type fileSentStore776 struct {
	mu   sync.Mutex
	path string
}

func (s *fileSentStore776) Seen(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if line == key {
			return true, nil
		}
	}
	return false, nil
}

func (s *fileSentStore776) Mark(ctx context.Context, key string, _ time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(key + "\n")
	syncErr := f.Sync()
	closeErr := f.Close()
	return errors.Join(writeErr, syncErr, closeErr)
}

type boundaryCodec776 struct {
	account identity.AccountRef
}

func (c boundaryCodec776) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:       string(d.Receipt),
		DedupKey: string(d.Receipt),
		Tenant:   c.account.Tenant,
		Platform: c.account.Platform,
		Account:  c.account.Account,
		Chat:     event.Chat{ID: "chat-776"},
	}, nil
}

func (boundaryCodec776) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

type commitSignalWAL776 struct {
	*wal.WAL
	once      sync.Once
	committed chan transport.Receipt
}

func (s *commitSignalWAL776) Commit(ctx context.Context, receipt transport.Receipt) error {
	err := s.WAL.Commit(ctx, receipt)
	if err == nil {
		s.once.Do(func() { close(s.committed) })
	}
	return err
}

func boundaryEffect776(e event.Event) effect.Effect {
	return effect.Effect{
		ID:       "eff-" + e.DedupKey,
		DedupKey: "eff-" + e.DedupKey,
		ShardKey: "s",
		Action:   effect.ActionSend,
		Chat:     e.Chat,
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "reply:" + e.DedupKey},
		}},
	}
}

// 回归 #776：发送已成功且 SentStore.Mark 已持久化，但 outbox commit 帧
// 写入失败（模拟发送后、提交前崩溃）时：
//   - SentStore 保留 mark：重启重放抑制重复 transport send，并把 effect 提交；
//   - SentStore 丢失（空 store）：重启重放再次发送，明确 at-least-once 边界并提交。
func TestSentBeforeOutboxCommitBoundary776(t *testing.T) {
	for _, tc := range []struct {
		name        string
		persistSent bool
		wantResend  int32
	}{
		{name: "persisted-sent-mark-suppresses-duplicate", persistSent: true, wantResend: 0},
		{name: "missing-sent-mark-resends-at-least-once", persistSent: false, wantResend: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			root := t.TempDir()
			walDir := filepath.Join(root, "wal")
			outboxDir := filepath.Join(root, "outbox")
			sentPath := filepath.Join(root, "sent.keys")
			account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "boundary-776"}
			commitFault := errors.New("injected commit frame crash")

			// 第一次运行：真实发送 1 次 + DedupSend Mark 持久化，随后 commit 帧失败。
			store1 := &fileSentStore776{path: sentPath}
			var sends1 atomic.Int32
			var faultArmed atomic.Bool
			faultArmed.Store(true)
			commitErrCh := make(chan error, 1)
			box1, err := openWithHooks(ctx, Config{
				Dir:         outboxDir,
				Workers:     1,
				MaxAttempts: 1,
				RetryDelay:  time.Millisecond,
				Send: effect.DedupSend(store1, func(context.Context, effect.Effect) error {
					sends1.Add(1)
					return nil
				}, time.Hour),
				OnError: func(_ effect.Effect, err error) {
					select {
					case commitErrCh <- err:
					default:
					}
				},
			}, openHooks{appendFault: func(typ uint16) error {
				if typ == frameCommit && faultArmed.CompareAndSwap(true, false) {
					return commitFault
				}
				return nil
			}})
			if err != nil {
				t.Fatalf("openWithHooks first: %v", err)
			}
			w1, err := wal.Open(walDir)
			if err != nil {
				t.Fatalf("wal.Open first: %v", err)
			}
			obs1 := &commitSignalWAL776{WAL: w1, committed: make(chan transport.Receipt, 1)}
			src1 := mock.NewSource(account)
			var rt1 *runtime.Runtime
			rt1, err = runtime.New(runtime.Config{
				Account:     account,
				Sources:     []transport.Source{src1},
				Codec:       boundaryCodec776{account: account},
				Spool:       obs1,
				Outbox:      box1,
				CloseOutbox: true,
				Handler: runtime.HandlerFunc(func(hctx context.Context, e event.Event) error {
					return rt1.Emit(hctx, boundaryEffect776(e))
				}),
			})
			if err != nil {
				_ = box1.Close(ctx)
				_ = w1.Close()
				t.Fatalf("runtime.New first: %v", err)
			}
			if err := rt1.Start(ctx); err != nil {
				_ = box1.Close(ctx)
				_ = w1.Close()
				t.Fatalf("Start first: %v", err)
			}
			if !src1.Push(transport.Delivery{Receipt: "r-776", Raw: transport.RawEvent{Payload: []byte("x")}}) {
				t.Fatal("Push first delivery failed")
			}
			select {
			case <-obs1.committed:
			case <-time.After(5 * time.Second):
				t.Fatal("first event was not committed to WAL")
			}
			select {
			case err := <-commitErrCh:
				if !errors.Is(err, commitFault) {
					t.Fatalf("commit failure = %v, want %v", err, commitFault)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("outbox commit fault was not reported")
			}
			if got := sends1.Load(); got != 1 {
				t.Fatalf("first run transport sends = %d, want 1", got)
			}
			if seen, err := store1.Seen(ctx, "eff-r-776"); err != nil || !seen {
				t.Fatalf("sent store after first send = %v/%v, want seen/nil", seen, err)
			}
			if got := box1.Pending(); got != 1 {
				t.Fatalf("uncommitted outbox pending after crash boundary = %d, want 1", got)
			}
			if frames := readLogFrames(t, outboxDir); len(frames) != 1 || frames[0].typ != frameEffect {
				t.Fatalf("frames after commit fault = %+v, want only effect frame (commit missing)", frames)
			}
			if err := rt1.Stop(ctx); err != nil {
				t.Fatalf("Stop first: %v", err)
			}
			if err := w1.Close(); err != nil {
				t.Fatalf("wal.Close first: %v", err)
			}

			// 第二次运行：重开同一 WAL/outbox；按场景选择是否保留 SentStore mark。
			w2, err := wal.Open(walDir)
			if err != nil {
				t.Fatalf("wal.Open recovery: %v", err)
			}
			defer func() { _ = w2.Close() }()
			store2 := &fileSentStore776{path: sentPath}
			if !tc.persistSent {
				store2 = &fileSentStore776{path: filepath.Join(root, "empty-sent.keys")}
			}
			var sends2 atomic.Int32
			box2, err := openWithHooks(ctx, Config{
				Dir:     outboxDir,
				Workers: 1,
				Send: effect.DedupSend(store2, func(context.Context, effect.Effect) error {
					sends2.Add(1)
					return nil
				}, time.Hour),
			}, openHooks{})
			if err != nil {
				t.Fatalf("openWithHooks recovery: %v", err)
			}
			src2 := mock.NewSource(account)
			rt2, err := runtime.New(runtime.Config{
				Account:     account,
				Sources:     []transport.Source{src2},
				Codec:       boundaryCodec776{account: account},
				Spool:       w2,
				Outbox:      box2,
				CloseOutbox: true,
				Handler: runtime.HandlerFunc(func(hctx context.Context, e event.Event) error {
					return rt2Error("replay handler should not run for committed WAL event")
				}),
			})
			if err != nil {
				_ = box2.Close(ctx)
				t.Fatalf("runtime.New recovery: %v", err)
			}
			if err := rt2.Start(ctx); err != nil {
				_ = box2.Close(ctx)
				t.Fatalf("Start recovery: %v", err)
			}
			if err := box2.WaitIdle(ctx); err != nil {
				t.Fatalf("WaitIdle recovery: %v", err)
			}
			if got := sends2.Load(); got != tc.wantResend {
				t.Fatalf("recovery transport resends = %d, want %d", got, tc.wantResend)
			}
			if stats := w2.Stats(); stats.Pending != 0 || stats.Committed != 1 {
				t.Fatalf("WAL stats after recovery = %+v, want pending=0 committed=1", stats)
			}
			if frames := readLogFrames(t, outboxDir); len(frames) != 2 || frames[0].typ != frameEffect || frames[1].typ != frameCommit {
				t.Fatalf("frames after recovery = %+v, want effect+commit", frames)
			}
			if err := rt2.Stop(ctx); err != nil {
				t.Fatalf("Stop recovery: %v", err)
			}
		})
	}
}

func rt2Error(msg string) error { return errors.New(msg) }
