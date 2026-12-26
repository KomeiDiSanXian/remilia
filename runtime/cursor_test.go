package runtime

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// TestRuntimeCommitsSourceCursorAfterAppend 使用 synctest 虚拟时钟与 Wait
// 等待 runtime 处理完事件并提交游标，不再依赖真实时间轮询（#729）。
func TestRuntimeCommitsSourceCursorAfterAppend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		src := mock.NewSource(account)
		rt, _ := testRuntime(t, account, src, HandlerFunc(func(context.Context, event.Event) error { return nil }))
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = rt.Stop(context.Background()) }()

		cursor := transport.Cursor("tg:42")
		if !src.Push(transport.Delivery{Receipt: "r1", Cursor: &cursor, Raw: transport.RawEvent{Payload: []byte("chat")}}) {
			t.Fatal("push failed")
		}
		// Wait 返回时 runtime 的所有 goroutine 均已阻塞：事件已追加并提交游标。
		synctest.Wait()
		cursors := src.Cursors()
		if len(cursors) != 1 || cursors[0] != cursor {
			t.Fatalf("cursors = %+v", cursors)
		}
	})
}
