package fileoutbox

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func eff(key, shard string) effect.Effect {
	return effect.Effect{ID: key, DedupKey: key, ShardKey: shard, Action: effect.ActionSend}
}

func writeEffectFrame(t *testing.T, dir string, seq uint64, e effect.Effect) {
	t.Helper()
	payload, err := jsonx.Marshal(e)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	framePayload := append(encodeSeq(seq), payload...)
	var header [headerSize]byte
	binary.BigEndian.PutUint32(header[0:4], magic)
	binary.BigEndian.PutUint16(header[4:6], version)
	binary.BigEndian.PutUint16(header[6:8], frameEffect)
	binary.BigEndian.PutUint32(header[8:12], uint32(len(framePayload)))
	binary.BigEndian.PutUint32(header[12:16], crc32.Checksum(framePayload, castagnoli))
	path := filepath.Join(dir, "outbox.log")
	if err := os.WriteFile(path, append(header[:], framePayload...), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEnqueueDedupAndOrder(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got []string
	o, err := OpenAndStart(ctx, Config{
		Dir:     t.TempDir(),
		Workers: 2,
		Send: func(_ context.Context, e effect.Effect) error {
			mu.Lock()
			got = append(got, e.DedupKey)
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, key := range []string{"a", "b", "a"} {
		if err := o.Enqueue(ctx, eff(key, "s1")); err != nil {
			t.Fatalf("Enqueue(%s): %v", key, err)
		}
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got = %v, want [a b]", got)
	}
}

func TestReplayUncommittedFromFile(t *testing.T) {
	dir := t.TempDir()
	writeEffectFrame(t, dir, 1, eff("replay", "s"))
	var got atomic.Int32
	o, err := OpenAndStart(context.Background(), Config{
		Dir: dir,
		Send: func(context.Context, effect.Effect) error {
			got.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	waitFor(t, func() bool { return got.Load() == 1 })
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// committed effect must not replay after reopen
	var again atomic.Int32
	o2, err := OpenAndStart(context.Background(), Config{
		Dir: dir,
		Send: func(context.Context, effect.Effect) error {
			again.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if again.Load() != 0 {
		t.Fatalf("committed effect replayed %d times", again.Load())
	}
	if err := o2.Close(context.Background()); err != nil {
		t.Fatalf("Close 2: %v", err)
	}
}

func TestRetryDeadLetter(t *testing.T) {
	var dead atomic.Int32
	o, err := OpenAndStart(context.Background(), Config{
		Dir:         t.TempDir(),
		Workers:     1,
		MaxAttempts: 2,
		Send:        func(context.Context, effect.Effect) error { return errors.New("permanent") },
		OnDeadLetter: func(effect.Effect, error) {
			dead.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff("a", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if dead.Load() != 1 {
		t.Fatalf("dead letters = %d, want 1", dead.Load())
	}
}

func TestBackpressure(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	o, err := OpenAndStart(context.Background(), Config{
		Dir:       t.TempDir(),
		Workers:   1,
		QueueSize: 1,
		Send: func(context.Context, effect.Effect) error {
			started <- struct{}{}
			<-release
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff("a", "s")); err != nil {
		t.Fatalf("first Enqueue: %v", err)
	}
	<-started
	if err := o.Enqueue(context.Background(), eff("b", "s")); err != nil {
		t.Fatalf("second Enqueue: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff("c", "s")); !errors.Is(err, ErrBackpressure) {
		t.Fatalf("third Enqueue = %v, want ErrBackpressure", err)
	}
	close(release)
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestClosedRejectsEnqueue(t *testing.T) {
	o, err := OpenAndStart(context.Background(), Config{
		Dir:  t.TempDir(),
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff("a", "s")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Enqueue after close = %v, want ErrClosed", err)
	}
}

func TestOpenDefersWorkers(t *testing.T) {
	sent := make(chan struct{}, 1)
	dir := t.TempDir()
	o, err := Open(context.Background(), Config{
		Dir:     dir,
		Workers: 1,
		Send: func(context.Context, effect.Effect) error {
			sent <- struct{}{}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	select {
	case <-sent:
		t.Fatal("Open must not start sending")
	case <-time.After(100 * time.Millisecond):
	}
	if err := o.Enqueue(context.Background(), effect.Effect{
		ID: "e1", DedupKey: "d1", ShardKey: "s", Action: effect.ActionSend, Chat: event.Chat{ID: "c"},
	}); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("Enqueue before Start = %v, want ErrNotStarted", err)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestStartOnceAndAfterClose(t *testing.T) {
	o, err := Open(context.Background(), Config{
		Dir:  t.TempDir(),
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Start(context.Background()); !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("second Start = %v, want ErrAlreadyStarted", err)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := o.Start(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close = %v, want ErrClosed", err)
	}
}
