package poll

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/connector/conformance"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func pollAccount() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"}
}

func pollNow() time.Time {
	return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
}

func rssFeed(items ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><rss version="2.0"><channel><title>Test Feed</title>`)
	for _, item := range items {
		b.WriteString(item)
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

func rssItemXML(id, title, summary, author, published string) string {
	return fmt.Sprintf(`<item><guid>%s</guid><title>%s</title><link>https://example.com/%s</link><description>%s</description><author>%s</author><pubDate>%s</pubDate></item>`,
		id, title, id, summary, author, published)
}

func basePollConfig(t *testing.T, serverURL string, st state.Store) Config {
	t.Helper()
	return Config{
		Account: pollAccount(),
		Name:    "feed",
		State:   st,
		URL:     serverURL,
		Now:     pollNow,
	}
}

func newPollSource(t *testing.T, cfg Config) *Source {
	t.Helper()
	src, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := src.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = src.Close(closeCtx)
	})
	return src
}

func decodeConnectorEvent(t *testing.T, src *Source, d transport.Delivery) event.Event {
	t.Helper()
	if d.Receipt == "" {
		t.Fatal("empty receipt")
	}
	if got := d.Raw.Headers[connector.HeaderConnector]; got != src.Name() {
		t.Fatalf("connector header = %q, want %q", got, src.Name())
	}
	ev, err := connector.NewCodec(nil).Decode(d)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if string(d.Receipt) != ev.DedupKey {
		t.Fatalf("Receipt = %q, DedupKey = %q", d.Receipt, ev.DedupKey)
	}
	if err := ev.Validate(); err != nil {
		t.Fatalf("event.Validate: %v", err)
	}
	return ev
}

func TestPollConditionalRequests304AndIncrementalItems(t *testing.T) {
	now := pollNow()
	var mu sync.Mutex
	var requests []http.Header
	feedBody := rssFeed(
		rssItemXML("item-1", "One", "first", "alice", "Sat, 19 Dec 2026 10:00:00 GMT"),
		rssItemXML("item-2", "Two", "second", "bob", "Sat, 19 Dec 2026 10:05:00 GMT"),
	)
	etag := `"v1"`
	lastModified := "Sat, 19 Dec 2026 11:00:00 GMT"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Header.Clone())
		currentFeed := feedBody
		currentEtag := etag
		currentLM := lastModified
		mu.Unlock()
		notModified := false
		if incoming := r.Header.Get("If-None-Match"); incoming != "" {
			notModified = incoming == currentEtag
		} else if incoming := r.Header.Get("If-Modified-Since"); incoming != "" {
			notModified = incoming == currentLM
		}
		if notModified {
			w.Header().Set("ETag", currentEtag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Header().Set("ETag", currentEtag)
		w.Header().Set("Last-Modified", currentLM)
		_, _ = io.WriteString(w, currentFeed)
	}))
	defer server.Close()

	st := state.NewMemory()
	cfg := basePollConfig(t, server.URL, st)
	cfg.Now = func() time.Time { return now }
	src := newPollSource(t, cfg)
	ctx := context.Background()
	recording := spool.NewMemory()

	deliveries, err := src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("first PollOnce: %v", err)
	}
	if len(deliveries) != 2 {
		t.Fatalf("first PollOnce returned %d deliveries, want 2", len(deliveries))
	}
	for _, d := range deliveries {
		ev := decodeConnectorEvent(t, src, d)
		if ev.Chat.ID != "connector:feed" || ev.Kind != event.KindNotice || ev.NativeID == "" {
			t.Fatalf("mapped event = %+v", ev)
		}
		if d.Cursor == nil || !strings.HasPrefix(string(*d.Cursor), CursorPrefix) {
			t.Fatalf("cursor = %v", d.Cursor)
		}
		if _, err := recording.Append(ctx, d); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := src.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		if err := src.CommitCursor(ctx, *d.Cursor); err != nil {
			t.Fatalf("CommitCursor: %v", err)
		}
	}
	mu.Lock()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	if requests[0].Get("If-None-Match") != "" || requests[0].Get("If-Modified-Since") != "" {
		t.Fatalf("first request unexpectedly conditional: %+v", requests[0])
	}
	mu.Unlock()
	raw, err := st.Get(ctx, StateNamespace(cfg.Name), StateKey)
	if err != nil {
		t.Fatalf("state Get: %v", err)
	}
	var persisted pollState
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if persisted.SchemaVersion != StateSchemaVersion || persisted.ETag != etag || persisted.LastModified != lastModified ||
		len(persisted.Seen) != 2 || persisted.LastError != "" || !persisted.LastSuccess.Equal(now) {
		t.Fatalf("persisted state = %+v", persisted)
	}
	if stats := src.Status(); stats.Intake != 2 || stats.Accepted != 2 || !stats.Health.Ready {
		t.Fatalf("stats after first poll = %+v", stats)
	}

	// 304：带 If-None-Match/If-Modified-Since，不产生 delivery，成功时间更新。
	now = now.Add(time.Minute)
	deliveries, err = src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("304 PollOnce: %v", err)
	}
	if len(deliveries) != 0 {
		t.Fatalf("304 returned %d deliveries", len(deliveries))
	}
	mu.Lock()
	if len(requests) != 2 || requests[1].Get("If-None-Match") != etag || requests[1].Get("If-Modified-Since") != lastModified {
		t.Fatalf("second request headers = %+v", requests[len(requests)-1])
	}
	mu.Unlock()
	if stats := src.Status(); stats.Errors != 0 || !stats.Health.LastSuccess.Equal(now) || !stats.Health.Ready {
		t.Fatalf("status after 304 = %+v", stats)
	}

	// 新增条目：服务端返回 200 全量 feed，已见条目跳过，仅返回新条目。
	mu.Lock()
	feedBody = rssFeed(
		rssItemXML("item-1", "One", "first", "alice", "Sat, 19 Dec 2026 10:00:00 GMT"),
		rssItemXML("item-2", "Two", "second", "bob", "Sat, 19 Dec 2026 10:05:00 GMT"),
		rssItemXML("item-3", "Three", "third", "carol", "Sat, 19 Dec 2026 11:30:00 GMT"),
	)
	etag = `"v2"`
	mu.Unlock()
	deliveries, err = src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("incremental PollOnce: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("incremental deliveries = %d, want 1", len(deliveries))
	}
	ev := decodeConnectorEvent(t, src, deliveries[0])
	if ev.NativeID == "" || ev.Segments[0].Text != "Three: third" {
		t.Fatalf("new event = %+v", ev)
	}
	if err := src.Ack(ctx, deliveries[0].Receipt); err != nil {
		t.Fatalf("Ack incremental: %v", err)
	}
	if err := src.CommitCursor(ctx, *deliveries[0].Cursor); err != nil {
		t.Fatalf("CommitCursor incremental: %v", err)
	}
	raw, err = st.Get(ctx, StateNamespace(cfg.Name), StateKey)
	if err != nil {
		t.Fatalf("state Get 2: %v", err)
	}
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode state 2: %v", err)
	}
	if persisted.ETag != etag || len(persisted.Seen) != 3 {
		t.Fatalf("state after incremental = %+v", persisted)
	}
	if stats := src.Status(); stats.Intake != 3 || stats.Duplicates == 0 || stats.Accepted != 3 {
		t.Fatalf("stats after incremental = %+v", stats)
	}
}

func TestPollRestartPersistenceAndCrashDedupWindow(t *testing.T) {
	base := state.NewMemory()
	accountA := pollAccount()
	accountB := identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "b"}
	scopedA := state.Scoped(base, accountA.Key())
	scopedB := state.Scoped(base, accountB.Key())
	now := pollNow()

	var mu sync.Mutex
	items := []string{rssItemXML("a", "Item A", "a", "alice", "Sat, 19 Dec 2026 10:00:00 GMT")}
	etag := `"v1"`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		currentItems := append([]string(nil), items...)
		currentETag := etag
		mu.Unlock()
		w.Header().Set("ETag", currentETag)
		_, _ = io.WriteString(w, rssFeed(currentItems...))
	}))
	defer server.Close()

	cfgA := basePollConfig(t, server.URL, scopedA)
	cfgA.Now = func() time.Time { return now }
	src := newPollSource(t, cfgA)
	ctx := context.Background()
	first, err := src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("first = %d deliveries", len(first))
	}
	recording := spool.NewMemory()
	if _, err := recording.Append(ctx, first[0]); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := src.Ack(ctx, first[0].Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if err := src.CommitCursor(ctx, *first[0].Cursor); err != nil {
		t.Fatalf("CommitCursor: %v", err)
	}
	if err := src.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 重启（同一账号作用域 state）后新增条目只投递一次，不重复旧条目。
	mu.Lock()
	items = append(items, rssItemXML("b", "Item B", "b", "bob", "Sat, 19 Dec 2026 10:05:00 GMT"))
	etag = `"v2"`
	mu.Unlock()
	restarted := newPollSource(t, cfgA)
	if !restarted.Ready() {
		t.Fatalf("restarted not ready: %+v", restarted.Status())
	}
	next, err := restarted.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce restarted: %v", err)
	}
	if len(next) != 1 {
		t.Fatalf("restarted deliveries = %d, want 1 new item", len(next))
	}
	if next[0].Receipt == first[0].Receipt {
		t.Fatal("restarted source returned duplicate old receipt")
	}
	if _, err := recording.Append(ctx, next[0]); err != nil {
		t.Fatalf("Append next: %v", err)
	}
	if err := restarted.Ack(ctx, next[0].Receipt); err != nil {
		t.Fatalf("Ack next: %v", err)
	}
	if err := restarted.CommitCursor(ctx, *next[0].Cursor); err != nil {
		t.Fatalf("CommitCursor next: %v", err)
	}
	if sp := recording.Stats(); sp.Appended != 2 || sp.Deduped != 0 {
		t.Fatalf("spool stats after restart = %+v, want 2 unique appended", sp)
	}

	// 账号隔离：另一个账号作用域 state 从零开始，能看到两份条目。
	cfgB := basePollConfig(t, server.URL, scopedB)
	cfgB.Now = func() time.Time { return now }
	srcB := newPollSource(t, cfgB)
	deliveriesB, err := srcB.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce B: %v", err)
	}
	if len(deliveriesB) != 2 {
		t.Fatalf("account B deliveries = %d, want 2 (isolated cursor)", len(deliveriesB))
	}

	// 崩溃窗口：append+ack 后、cursor 提交前退出；重启重拉同一 feed，同一 Receipt
	// 被 spool 吸收（at-least-once 文档窗口内不重复处理）。
	scopedCrash := state.Scoped(state.NewMemory(), accountA.Key())
	cfgCrash := basePollConfig(t, server.URL, scopedCrash)
	cfgCrash.Now = func() time.Time { return now }
	crashSrc := newPollSource(t, cfgCrash)
	crashFirst, err := crashSrc.PollOnce(ctx)
	if err != nil {
		t.Fatalf("crash PollOnce: %v", err)
	}
	if len(crashFirst) != 2 {
		t.Fatalf("crash deliveries = %d, want 2", len(crashFirst))
	}
	crashSpool := spool.NewMemory()
	for _, d := range crashFirst {
		if _, err := crashSpool.Append(ctx, d); err != nil {
			t.Fatalf("crash Append: %v", err)
		}
		if err := crashSrc.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("crash Ack: %v", err)
		}
	}
	// 不 CommitCursor 直接关闭，模拟崩溃。
	if err := crashSrc.Close(ctx); err != nil {
		t.Fatalf("crash Close: %v", err)
	}
	recovered := newPollSource(t, cfgCrash)
	replayed, err := recovered.PollOnce(ctx)
	if err != nil {
		t.Fatalf("recovered PollOnce: %v", err)
	}
	if len(replayed) != 2 {
		t.Fatalf("recovered deliveries = %d, want replay of 2 uncommitted items", len(replayed))
	}
	for i, d := range replayed {
		if d.Receipt != crashFirst[i].Receipt {
			t.Fatalf("replayed receipt[%d] = %q, want %q", i, d.Receipt, crashFirst[i].Receipt)
		}
		if _, err := crashSpool.Append(ctx, d); err != nil {
			t.Fatalf("crash replay Append: %v", err)
		}
	}
	if sp := crashSpool.Stats(); sp.Appended != 2 || sp.Deduped != 2 {
		t.Fatalf("crash spool stats = %+v, want appended=2 deduped=2", sp)
	}
}

func TestPollFailureBackoffHealthPersistentAndRecovery(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(status.Load())
		if code == http.StatusOK {
			w.Header().Set("ETag", `"ok"`)
			_, _ = io.WriteString(w, rssFeed(rssItemXML("ok-1", "OK", "recovered", "alice", "Sat, 19 Dec 2026 10:00:00 GMT")))
			return
		}
		if code == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "3")
		}
		w.WriteHeader(code)
	}))
	defer server.Close()

	now := pollNow()
	st := state.NewMemory()
	cfg := basePollConfig(t, server.URL, st)
	cfg.Now = func() time.Time { return now }
	cfg.BackoffInitial = 50 * time.Millisecond
	cfg.BackoffMax = 200 * time.Millisecond
	src := newPollSource(t, cfg)
	ctx := context.Background()

	expectedDelays := []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 200 * time.Millisecond}
	for i, wantDelay := range expectedDelays {
		if _, err := src.PollOnce(ctx); !errors.Is(err, connector.ErrUpstream) {
			t.Fatalf("failure %d = %v, want ErrUpstream", i, err)
		}
		if src.Ready() {
			t.Fatalf("failure %d: Ready true, want false", i)
		}
		stats := src.Status()
		if stats.Health.ConsecutiveFailures != i+1 || stats.Errors != uint64(i+1) || stats.Rejected != uint64(i+1) {
			t.Fatalf("failure %d stats = %+v", i, stats)
		}
		if !stats.Health.BackoffUntil.Equal(now.Add(wantDelay)) {
			t.Fatalf("failure %d BackoffUntil = %s, want %s", i, stats.Health.BackoffUntil, now.Add(wantDelay))
		}
		if !stats.Health.LastErrorAt.Equal(now) || stats.Health.LastError == "" {
			t.Fatalf("failure %d health = %+v", i, stats.Health)
		}
		if err := src.LastError(); err == nil {
			t.Fatalf("failure %d LastError nil", i)
		}
		raw, err := st.Get(ctx, StateNamespace(cfg.Name), StateKey)
		if err != nil {
			t.Fatalf("state Get failure %d: %v", i, err)
		}
		var persisted pollState
		if err := jsonx.Unmarshal(raw, &persisted); err != nil {
			t.Fatalf("decode state: %v", err)
		}
		if persisted.ConsecutiveFailures != i+1 || persisted.LastError == "" ||
			!persisted.BackoffUntil.Equal(now.Add(wantDelay)) || persisted.SchemaVersion != StateSchemaVersion {
			t.Fatalf("failure %d persisted = %+v", i, persisted)
		}
	}
	// 429 Retry-After 覆盖指数退避但不超过 BackoffMax。
	status.Store(http.StatusTooManyRequests)
	if _, err := src.PollOnce(ctx); !errors.Is(err, connector.ErrUpstream) {
		t.Fatalf("429 = %v, want ErrUpstream", err)
	}
	if got := src.Status().Health.BackoffUntil; !got.Equal(now.Add(200 * time.Millisecond)) {
		t.Fatalf("429 BackoffUntil = %s, want capped max %s", got, now.Add(200*time.Millisecond))
	}

	// 重启加载持久错误状态：Ready=false、LastError 保留，成功后恢复并持久清除。
	if err := src.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	restarted := newPollSource(t, cfg)
	if restarted.Ready() {
		t.Fatal("restarted with persisted error must not be ready")
	}
	if restarted.LastError() == nil || restarted.Status().Health.ConsecutiveFailures != 5 {
		t.Fatalf("persisted health not loaded: %+v", restarted.Status().Health)
	}
	status.Store(http.StatusOK)
	now = now.Add(time.Minute)
	deliveries, err := restarted.PollOnce(ctx)
	if err != nil {
		t.Fatalf("recovery PollOnce: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("recovery deliveries = %d, want 1", len(deliveries))
	}
	if err := restarted.Ack(ctx, deliveries[0].Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if err := restarted.CommitCursor(ctx, *deliveries[0].Cursor); err != nil {
		t.Fatalf("CommitCursor: %v", err)
	}
	health := restarted.Status().Health
	if !health.Ready || health.LastError != "" || !health.LastErrorAt.IsZero() ||
		health.ConsecutiveFailures != 0 || !health.BackoffUntil.IsZero() || !health.LastSuccess.Equal(now) {
		t.Fatalf("recovered health = %+v", health)
	}
	if err := restarted.LastError(); err != nil {
		t.Fatalf("LastError after recovery = %v", err)
	}
	raw, err := st.Get(ctx, StateNamespace(cfg.Name), StateKey)
	if err != nil {
		t.Fatalf("state Get recovered: %v", err)
	}
	var persisted pollState
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode recovered state: %v", err)
	}
	if persisted.LastError != "" || persisted.ConsecutiveFailures != 0 || !persisted.BackoffUntil.IsZero() || persisted.SchemaVersion != StateSchemaVersion {
		t.Fatalf("persisted recovered state = %+v", persisted)
	}
}

func TestPollRecvBackoffWaitsExponentialAndCancels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	st := state.NewMemory()
	cfg := basePollConfig(t, server.URL, st)
	cfg.BackoffInitial = 10 * time.Millisecond
	cfg.BackoffMax = 25 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	var mu sync.Mutex
	var waits []time.Duration
	cfg.Wait = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		waits = append(waits, d)
		n := len(waits)
		mu.Unlock()
		if n == 4 {
			cancel()
			return context.Canceled
		}
		return nil
	}
	src := newPollSource(t, cfg)
	err := func() error {
		_, recvErr := src.Recv(ctx)
		return recvErr
	}()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Recv = %v, want context.Canceled", err)
	}
	if got, want := waits, []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 25 * time.Millisecond, 25 * time.Millisecond}; len(got) != len(want) {
		t.Fatalf("waits = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("wait[%d] = %s, want %s (all=%v)", i, got[i], want[i], got)
			}
		}
	}
}

func TestPollRecvCancelDuringFetchAndClose(t *testing.T) {
	t.Run("context-cancel", func(t *testing.T) {
		started := make(chan struct{})
		requestDone := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(requestDone)
		}))
		defer server.Close()
		st := state.NewMemory()
		cfg := basePollConfig(t, server.URL, st)
		src := newPollSource(t, cfg)
		ctx, cancel := context.WithCancel(t.Context())
		recvCh := make(chan error, 1)
		go func() {
			_, err := src.Recv(ctx)
			recvCh <- err
		}()
		<-started
		cancel()
		select {
		case err := <-recvCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Recv = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Recv did not stop after cancel (deadlock guard)")
		}
		<-requestDone
		if src.Status().Health.LastError != "" {
			t.Fatalf("cancel recorded as persistent error: %+v", src.Status().Health)
		}
		if src.LastError() != nil {
			t.Fatalf("cancel LastError = %v", src.LastError())
		}
	})
	t.Run("close-in-flight", func(t *testing.T) {
		started := make(chan struct{})
		requestDone := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(requestDone)
		}))
		defer server.Close()
		st := state.NewMemory()
		cfg := basePollConfig(t, server.URL, st)
		src := newPollSource(t, cfg)
		recvCh := make(chan error, 1)
		go func() {
			_, err := src.Recv(t.Context())
			recvCh <- err
		}()
		<-started
		if err := src.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-recvCh:
			if !errors.Is(err, connector.ErrClosed) {
				t.Fatalf("Recv after Close = %v, want ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Recv did not stop after Close (deadlock guard)")
		}
		<-requestDone
		if src.Ready() {
			t.Fatal("Ready true after Close")
		}
	})
}

type failPutStore struct {
	state.Store
	mu   sync.Mutex
	fail bool
	puts int
}

func (s *failPutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	s.puts++
	fail := s.fail
	s.mu.Unlock()
	if fail {
		return errors.New("disk full")
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *failPutStore) setFail(v bool) {
	s.mu.Lock()
	s.fail = v
	s.mu.Unlock()
}

func TestPollNackRetryAndStateWriteFailure(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("ETag", `"v1"`)
		_, _ = io.WriteString(w, rssFeed(rssItemXML("item-1", "One", "first", "alice", "Sat, 19 Dec 2026 10:00:00 GMT")))
	}))
	defer server.Close()
	store := &failPutStore{Store: state.NewMemory()}
	cfg := basePollConfig(t, server.URL, store)
	src := newPollSource(t, cfg)
	ctx := context.Background()
	deliveries, err := src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d", len(deliveries))
	}
	d := deliveries[0]
	if err := src.Nack(ctx, d.Receipt, errors.New("spool quota exceeded")); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	stats := src.Status()
	if stats.Nacks != 1 || stats.Backpressure != 1 || stats.Accepted != 0 || stats.QueueDepth != 1 {
		t.Fatalf("stats after Nack = %+v", stats)
	}
	// Nack 后下一次 PollOnce 返回同一待确认 delivery，不重新请求上游。
	retry, err := src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce retry: %v", err)
	}
	if len(retry) != 1 || retry[0].Receipt != d.Receipt {
		t.Fatalf("retry deliveries = %+v, want receipt %q", retry, d.Receipt)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests after pending retry = %d, want 1", requests.Load())
	}
	if err := src.Ack(ctx, d.Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if stats := src.Status(); stats.Accepted != 1 || stats.QueueDepth != 0 {
		t.Fatalf("stats after Ack = %+v", stats)
	}

	// 游标状态写失败：返回 ErrState、CursorErrors 增加，不假装提交成功。
	store.setFail(true)
	if err := src.CommitCursor(ctx, *d.Cursor); !errors.Is(err, connector.ErrState) {
		t.Fatalf("CommitCursor with failing store = %v, want ErrState", err)
	}
	stats = src.Status()
	if stats.CursorErrors != 1 || stats.Errors != 1 || stats.Rejected != 1 {
		t.Fatalf("stats after cursor failure = %+v", stats)
	}
	if src.Ready() {
		t.Fatal("source ready after cursor persistence failure")
	}
	store.setFail(false)
	if err := src.CommitCursor(ctx, *d.Cursor); err != nil {
		t.Fatalf("CommitCursor retry: %v", err)
	}
	raw, err := store.Get(ctx, StateNamespace(cfg.Name), StateKey)
	if err != nil {
		t.Fatalf("state Get: %v", err)
	}
	var persisted pollState
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if len(persisted.Seen) != 1 {
		t.Fatalf("persisted seen = %+v", persisted.Seen)
	}
}

func TestPollSecretHeadersRedactionAndValidation(t *testing.T) {
	const inlineSecret = "inline-feed-secret-55"
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "feed.secret")
	const fileSecret = "file-feed-secret-99"
	if err := os.WriteFile(secretPath, []byte(fileSecret+"\r\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var requestHeader http.Header
	var headerMu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headerMu.Lock()
		requestHeader = r.Header.Clone()
		headerMu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "upstream failed token="+fileSecret)
	}))
	defer server.Close()
	cfg := basePollConfig(t, server.URL, state.NewMemory())
	cfg.SecretFile = secretPath
	cfg.Headers = map[string]string{"X-Custom": "custom-value", "Accept": "application/rss+xml"}
	src := newPollSource(t, cfg)
	ctx := context.Background()
	if _, err := src.PollOnce(ctx); !errors.Is(err, connector.ErrUpstream) {
		t.Fatalf("PollOnce = %v, want ErrUpstream", err)
	}
	headerMu.Lock()
	got := requestHeader
	headerMu.Unlock()
	if got.Get("Authorization") != "Bearer "+fileSecret {
		t.Fatalf("Authorization = %q", got.Get("Authorization"))
	}
	if got.Get("X-Custom") != "custom-value" || got.Get("Accept") != "application/rss+xml" || got.Get("User-Agent") != DefaultUserAgent {
		t.Fatalf("request headers = %+v", got)
	}
	statusRaw := string(mustJSON(t, src.Status()))
	if strings.Contains(statusRaw, fileSecret) || strings.Contains(statusRaw, "Bearer "+fileSecret) {
		t.Fatalf("status leaked secret: %s", statusRaw)
	}
	if err := src.LastError(); err == nil || strings.Contains(err.Error(), fileSecret) {
		t.Fatalf("LastError leaked or nil: %v", err)
	}
	_ = inlineSecret

	// 配置校验。
	invalid := []struct {
		name   string
		mutate func(*Config)
	}{
		{"account", func(c *Config) { c.Account = identity.AccountRef{} }},
		{"name", func(c *Config) { c.Name = "bad/name" }},
		{"url-missing", func(c *Config) { c.URL = "" }},
		{"url-remote-http", func(c *Config) { c.URL = "http://example.com/feed" }},
		{"url-credentials", func(c *Config) { c.URL = "https://user:pass@example.com/feed" }},
		{"secret-and-file", func(c *Config) { c.Secret = "x"; c.SecretFile = "y" }},
		{"header-name", func(c *Config) { c.Headers = map[string]string{"Bad Header": "x"} }},
		{"header-value", func(c *Config) { c.Headers = map[string]string{"X-Test": "a\r\nb"} }},
		{"conditional-header", func(c *Config) { c.Headers = map[string]string{"If-None-Match": `"x"`} }},
		{"secret-header-conflict", func(c *Config) { c.Secret = "x"; c.Headers = map[string]string{"Authorization": "y"} }},
		{"secret-header", func(c *Config) { c.SecretHeader = "Bad Header" }},
		{"interval-negative", func(c *Config) { c.Interval = -time.Second }},
		{"timeout-negative", func(c *Config) { c.Timeout = -time.Second }},
		{"body-negative", func(c *Config) { c.MaxBodyBytes = -1 }},
		{"max-items-negative", func(c *Config) { c.MaxItems = -1 }},
		{"max-seen-negative", func(c *Config) { c.MaxSeen = -1 }},
		{"backoff-initial-negative", func(c *Config) { c.BackoffInitial = -time.Second }},
		{"backoff-max-order", func(c *Config) { c.BackoffInitial = time.Second; c.BackoffMax = time.Millisecond }},
		{"template", func(c *Config) { c.Mapping.Text = "{{ .bad" }},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			cfg := basePollConfig(t, "https://example.com/feed", state.NewMemory())
			tc.mutate(&cfg)
			if err := cfg.Validate(); !errors.Is(err, connector.ErrInvalidConfig) {
				t.Fatalf("Validate = %v, want ErrInvalidConfig", err)
			}
			if _, err := New(cfg); !errors.Is(err, connector.ErrInvalidConfig) {
				t.Fatalf("New = %v, want ErrInvalidConfig", err)
			}
		})
	}
	missing := basePollConfig(t, "https://example.com/feed", state.NewMemory())
	missing.SecretFile = filepath.Join(dir, "missing")
	if err := missing.Validate(); err != nil {
		t.Fatalf("Validate must not read secret_file: %v", err)
	}
	if _, err := New(missing); !errors.Is(err, connector.ErrInvalidConfig) {
		t.Fatalf("New missing secret_file = %v, want ErrInvalidConfig", err)
	}
	noState := basePollConfig(t, "https://example.com/feed", nil)
	if _, err := New(noState); !errors.Is(err, connector.ErrInvalidConfig) {
		t.Fatalf("New without state = %v, want ErrInvalidConfig", err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(v)
	if err != nil {
		t.Fatalf("jsonx.Marshal: %v", err)
	}
	return raw
}

func TestPollMappingTemplatesAndDeterministicIdentity(t *testing.T) {
	feedBody := rssFeed(rssItemXML("post-9", "发布 🚀", "摘要", "Alice", "Sat, 19 Dec 2026 10:00:00 GMT"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, feedBody)
	}))
	defer server.Close()
	cfg := basePollConfig(t, server.URL, state.NewMemory())
	cfg.Mapping = connector.Mapping{
		Kind:       "notice",
		ChatID:     `feed/{{ .feed_title }}`,
		ChatName:   "{{ .feed_title }}",
		IsGroup:    true,
		UserID:     `{{ .author }}`,
		UserName:   `{{ upper .author }}`,
		Text:       `{{ .title }} [{{ .link }}]`,
		NativeID:   `{{ .id }}`,
		OccurredAt: `{{ .published }}`,
	}
	src := newPollSource(t, cfg)
	ctx := context.Background()
	deliveries, err := src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d", len(deliveries))
	}
	ev := decodeConnectorEvent(t, src, deliveries[0])
	if ev.Kind != event.KindNotice || ev.Chat.ID != "feed/Test Feed" || ev.Chat.Name != "Test Feed" || !ev.Chat.IsGroup ||
		ev.Sender.ID != "Alice" || ev.Sender.DisplayName != "ALICE" || ev.NativeID != "post-9" {
		t.Fatalf("mapped event = %+v", ev)
	}
	if len(ev.Segments) != 1 || ev.Segments[0].Text != "发布 🚀 [https://example.com/post-9]" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	wantKey := connector.MakeDedupKey(pollAccount(), cfg.Name, "feed/Test Feed", "post-9")
	if ev.DedupKey != wantKey || string(deliveries[0].Receipt) != wantKey {
		t.Fatalf("dedup = %q receipt = %q, want %q", ev.DedupKey, deliveries[0].Receipt, wantKey)
	}
	// 独立 source 重放相同 feed item 必须得到相同 DedupKey/Receipt。
	freshCfg := basePollConfig(t, server.URL, state.NewMemory())
	freshCfg.Mapping = cfg.Mapping
	fresh := newPollSource(t, freshCfg)
	freshDeliveries, err := fresh.PollOnce(ctx)
	if err != nil {
		t.Fatalf("fresh PollOnce: %v", err)
	}
	if len(freshDeliveries) != 1 || freshDeliveries[0].Receipt != deliveries[0].Receipt {
		t.Fatalf("fresh receipt = %v, want %q", freshDeliveries, deliveries[0].Receipt)
	}
}

func TestPollSeenBoundedAndDuplicates(t *testing.T) {
	var mu sync.Mutex
	items := []string{
		rssItemXML("1", "One", "s", "a", "Sat, 19 Dec 2026 10:00:00 GMT"),
		rssItemXML("2", "Two", "s", "a", "Sat, 19 Dec 2026 10:01:00 GMT"),
		rssItemXML("3", "Three", "s", "a", "Sat, 19 Dec 2026 10:02:00 GMT"),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body := rssFeed(items...)
		mu.Unlock()
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	cfg := basePollConfig(t, server.URL, state.NewMemory())
	cfg.MaxSeen = 2
	src := newPollSource(t, cfg)
	ctx := context.Background()
	deliveries, err := src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(deliveries) != 3 {
		t.Fatalf("deliveries = %d, want 3", len(deliveries))
	}
	for _, d := range deliveries {
		if err := src.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		if err := src.CommitCursor(ctx, *d.Cursor); err != nil {
			t.Fatalf("CommitCursor: %v", err)
		}
	}
	raw, err := cfg.State.Get(ctx, StateNamespace(cfg.Name), StateKey)
	if err != nil {
		t.Fatalf("state Get: %v", err)
	}
	var persisted pollState
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if len(persisted.Seen) != 2 {
		t.Fatalf("Seen len = %d, want bounded 2 (%+v)", len(persisted.Seen), persisted.Seen)
	}
	// 再次拉取相同 feed：Seen 上限淘汰了最旧条目 1，因此只有被淘汰的条目会再次
	// 投递（文档化的有界窗口），其余条目命中 Seen；状态长度保持有界。
	again, err := src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce again: %v", err)
	}
	if len(again) != 1 {
		t.Fatalf("again deliveries = %d, want 1 evicted oldest item", len(again))
	}
	if err := src.Ack(ctx, again[0].Receipt); err != nil {
		t.Fatalf("Ack again: %v", err)
	}
	if err := src.CommitCursor(ctx, *again[0].Cursor); err != nil {
		t.Fatalf("CommitCursor again: %v", err)
	}
	raw, err = cfg.State.Get(ctx, StateNamespace(cfg.Name), StateKey)
	if err != nil {
		t.Fatalf("state Get again: %v", err)
	}
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode state again: %v", err)
	}
	if len(persisted.Seen) != 2 {
		t.Fatalf("Seen len after second poll = %d, want bounded 2", len(persisted.Seen))
	}
	if stats := src.Status(); stats.Duplicates < 2 {
		t.Fatalf("duplicates counter = %d, want >=2", stats.Duplicates)
	}
}

func TestPollConnectRejectsCorruptOrUnsupportedCursorState(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{name: "corrupt-json", raw: []byte("{not-json")},
		{name: "unsupported-schema", raw: []byte(`{"schema_version":99}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := state.NewMemory()
			if err := st.Put(context.Background(), StateNamespace("feed"), StateKey, tc.raw); err != nil {
				t.Fatalf("seed state: %v", err)
			}
			cfg := basePollConfig(t, "https://example.com/feed", st)
			src, err := New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := src.Connect(context.Background()); !errors.Is(err, connector.ErrState) {
				t.Fatalf("Connect = %v, want ErrState", err)
			}
			if src.Ready() {
				t.Fatal("Ready true after failed state load")
			}
			_ = src.Close(context.Background())
		})
	}
}

func TestPollConcurrentCursorStatusAndAckRaceFree(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		_, _ = io.WriteString(w, rssFeed(rssItemXML("race-1", "Race", "summary", "alice", "Sat, 19 Dec 2026 10:00:00 GMT")))
	}))
	defer server.Close()
	cfg := basePollConfig(t, server.URL, state.NewMemory())
	src := newPollSource(t, cfg)
	ctx := context.Background()
	deliveries, err := src.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d", len(deliveries))
	}
	d := deliveries[0]
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for range 8 {
		wg.Go(func() {
			if err := src.Ack(ctx, d.Receipt); err != nil {
				errCh <- err
			}
			if err := src.Nack(ctx, "unknown", errors.New("x")); err != nil {
				errCh <- err
			}
			if err := src.CommitCursor(ctx, *d.Cursor); err != nil {
				errCh <- err
			}
			_, _ = src.PollOnce(ctx)
			_ = src.Status()
			_ = src.Ready()
			_ = src.LastError()
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent cursor/status error: %v", err)
	}
	raw, err := cfg.State.Get(ctx, StateNamespace(cfg.Name), StateKey)
	if err != nil {
		t.Fatalf("state Get: %v", err)
	}
	var persisted pollState
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if len(persisted.Seen) != 1 || persisted.ETag != `"v1"` {
		t.Fatalf("persisted state = %+v", persisted)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type trackingBody struct {
	io.Reader
	closed chan struct{}
	once   sync.Once
}

func (b *trackingBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func TestPollClosesResponseBodyOnStatusesAndSizeLimit(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		headers   map[string]string
		wantErrIs error
		maxBytes  int64
	}{
		{name: "500", status: http.StatusInternalServerError, wantErrIs: connector.ErrUpstream},
		{name: "200-oversize", status: http.StatusOK, body: strings.Repeat("x", 64), maxBytes: 16, wantErrIs: connector.ErrBodyTooLarge},
		{name: "200-bad-feed", status: http.StatusOK, body: "<not-feed/>", wantErrIs: connector.ErrParse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var closed chan struct{}
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := &trackingBody{Reader: strings.NewReader(tc.body), closed: make(chan struct{})}
				closed = body.closed
				resp := &http.Response{
					StatusCode: tc.status,
					Status:     http.StatusText(tc.status),
					Header:     make(http.Header),
					Body:       body,
					Request:    req,
				}
				for k, v := range tc.headers {
					resp.Header.Set(k, v)
				}
				return resp, nil
			})}
			cfg := basePollConfig(t, "https://example.com/feed", state.NewMemory())
			cfg.HTTPClient = client
			if tc.maxBytes > 0 {
				cfg.MaxBodyBytes = tc.maxBytes
			}
			src := newPollSource(t, cfg)
			_, err := src.PollOnce(context.Background())
			if !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("PollOnce = %v, want %v", err, tc.wantErrIs)
			}
			select {
			case <-closed:
			default:
				t.Fatal("response body was not closed")
			}
		})
	}

	// 304 也必须关闭 body 并成功返回。
	var closed304 chan struct{}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") == "" {
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(rssFeed())), Request: req}
			resp.Header.Set("ETag", `"v1"`)
			return resp, nil
		}
		body := &trackingBody{Reader: strings.NewReader(""), closed: make(chan struct{})}
		closed304 = body.closed
		return &http.Response{StatusCode: http.StatusNotModified, Header: http.Header{"Etag": []string{`"v1"`}}, Body: body, Request: req}, nil
	})}
	cfg := basePollConfig(t, "https://example.com/feed", state.NewMemory())
	cfg.HTTPClient = client
	src := newPollSource(t, cfg)
	ctx := context.Background()
	if _, err := src.PollOnce(ctx); err != nil {
		t.Fatalf("first PollOnce empty feed: %v", err)
	}
	if _, err := src.PollOnce(ctx); err != nil {
		t.Fatalf("304 PollOnce: %v", err)
	}
	select {
	case <-closed304:
	default:
		t.Fatal("304 response body was not closed")
	}
}

// #729：使用 synctest 虚拟时钟推进 5ms 请求超时，RoundTripper 在 bubble 内
// 持久阻塞于请求上下文取消，不依赖真实等待。
func TestPollRequestTimeoutClassifiedAsUpstream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		cfg := basePollConfig(t, "https://example.com/feed", state.NewMemory())
		cfg.HTTPClient = client
		cfg.Timeout = 5 * time.Millisecond
		src := newPollSource(t, cfg)
		if _, err := src.PollOnce(context.Background()); !errors.Is(err, connector.ErrUpstream) {
			t.Fatalf("PollOnce timeout = %v, want ErrUpstream", err)
		}
		if src.Ready() || src.LastError() == nil {
			t.Fatalf("timeout health not recorded: %+v", src.Status().Health)
		}
	})
}

// conformanceFeedServer 提供固定 feed，每次 Trigger 更新 feed；fresh source 与新
// source 都能看到同一条目，从而验证确定性 Receipt。
type conformanceFeedServer struct {
	mu   sync.Mutex
	body string
	srv  *httptest.Server
}

func newConformanceFeedServer() *conformanceFeedServer {
	s := &conformanceFeedServer{body: rssFeed()}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		body := s.body
		s.mu.Unlock()
		_, _ = io.WriteString(w, body)
	}))
	return s
}

func (s *conformanceFeedServer) setItem() {
	s.mu.Lock()
	s.body = rssFeed(rssItemXML("conf-1", "Conformance", "item", "alice", "Sat, 19 Dec 2026 10:00:00 GMT"))
	s.mu.Unlock()
}

func (s *conformanceFeedServer) close() { s.srv.Close() }

type conformancePollDriver struct{ feed *conformanceFeedServer }

func (d *conformancePollDriver) Trigger(ctx context.Context, _ bool) error {
	d.feed.setItem()
	return nil
}

func TestPollConformance(t *testing.T) {
	conformance.Run(t, conformance.Subject{
		Name:    "feed",
		Account: pollAccount(),
		New: func(tb testing.TB, env conformance.Env) (connector.Source, conformance.Driver, error) {
			feed := newConformanceFeedServer()
			tb.Cleanup(feed.close)
			cfg := Config{
				Account: env.Account,
				Name:    env.Name,
				State:   env.State,
				URL:     feed.srv.URL,
				Now:     pollNow,
			}
			src, err := New(cfg)
			if err != nil {
				return nil, nil, err
			}
			tb.Cleanup(func() { _ = src.Close(context.Background()) })
			return src, &conformancePollDriver{feed: feed}, nil
		},
	})
}
