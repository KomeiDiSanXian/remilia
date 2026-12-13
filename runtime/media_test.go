package runtime

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// TestEmitPreparesMediaWithoutBytesInOutbox 对应 #238：runtime 把本地媒体写入
// 内容寻址缓存并补 MediaHash，outbox 收到的 payload 只包含引用。
func TestEmitPreparesMediaWithoutBytesInOutbox(t *testing.T) {
	ctx := context.Background()
	store, err := media.Open(media.Config{Dir: t.TempDir(), MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("media.Open: %v", err)
	}
	defer store.Close()
	path := filepath.Join(t.TempDir(), "image.png")
	data := []byte("\x89PNG\r\n\x1a\nRUNTIME-MEDIA-PAYLOAD-238")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	got := make(chan effect.Effect, 1)
	outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			got <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	defer outbox.Close(context.Background())

	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   spool.NewMemory(),
		Outbox:  outbox,
		Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		Media:   store,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rt.Stop(ctx)

	e := effect.Effect{
		ID:       "e1",
		DedupKey: "e1",
		ShardKey: "s1",
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{{
			Type:  event.SegmentImage,
			Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))},
		}}},
	}
	if err := rt.Emit(ctx, e); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	var sent effect.Effect
	select {
	case sent = <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for outbox send")
	}
	hash := media.HashBytes(data)
	if sent.Message.Segments[0].MediaHash != hash || sent.Message.MediaHash != hash {
		t.Fatalf("media hash not attached: %+v", sent.Message)
	}
	payload, err := jsonx.Marshal(sent)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if bytes.Contains(payload, data) || bytes.Contains(payload, []byte("RUNTIME-MEDIA-PAYLOAD-238")) {
		t.Fatalf("outbox payload contains media bytes: %s", payload)
	}
	if stats := store.Stats(); stats.Entries != 1 {
		t.Fatalf("media store entries = %d, want 1", stats.Entries)
	}
}
