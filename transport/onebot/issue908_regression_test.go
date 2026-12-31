package onebot

// #908 回归：OneBot 历史查询会话类型缓存必须有 TTL/容量上限，
// 淘汰或过期后裸 chat ID 安全回落默认群聊路由，显式前缀不受影响。

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestOneBotChatScopeCacheBoundedAndEvictsSafely908(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		if c.Action == "get_friend_msg_history" {
			return `{"status":"ok","retcode":0,"data":{"messages":[{"message_id":10,"time":1700000000,"user_id":20002,"message":[{"type":"text","data":{"text":"dm"}}],"sender":{"user_id":20002}}]}}`
		}
		return `{"status":"ok","retcode":0,"data":{"messages":[{"message_id":11,"time":1700000000,"group_id":20002,"user_id":30003,"message":[{"type":"text","data":{"text":"group"}}],"sender":{"user_id":30003}}]}}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }

	// 通过 Decode 学习私聊会话，GetHistory 必须路由到 friend 历史。
	privatePayload := `{"post_type":"message","message_type":"private","sub_type":"friend","time":1700000000,"self_id":10001,"message_id":10,"user_id":20002,"message":[{"type":"text","data":{"text":"dm"}}],"sender":{"user_id":20002}}`
	if _, err := a.Decode(transport.Delivery{Receipt: "r-dm", Raw: transport.RawEvent{Payload: []byte(privatePayload)}}); err != nil {
		t.Fatalf("Decode private: %v", err)
	}
	if _, err := a.GetHistory(context.Background(), "20002", "", 10); err != nil {
		t.Fatalf("GetHistory known private: %v", err)
	}
	if calls := api.callsFor("get_friend_msg_history"); len(calls) != 1 || paramString(calls[0], "user_id") != "20002" {
		t.Fatalf("known private calls = %+v, want friend/20002", calls)
	}

	// 写入超过容量的大量不同 chat ID，缓存条目数必须保持在 cap 内并淘汰最旧项。
	for i := range maxChatScopes + 64 {
		now = now.Add(time.Second)
		a.rememberChatScope(strconv.Itoa(500000+i), false)
	}
	if got := a.chatScopes.Len(); got != maxChatScopes {
		t.Fatalf("chatScopes len = %d, want cap %d", got, maxChatScopes)
	}
	newest := strconv.Itoa(500000 + maxChatScopes + 63)
	if got := a.knownChatScope(newest); got != "private" {
		t.Fatalf("newest chat scope = %q, want private", got)
	}
	if got := a.knownChatScope("20002"); got != "" {
		t.Fatalf("evicted chat scope still present: %q", got)
	}

	// 被淘汰的裸 ID 安全回落默认群聊；显式 private: 前缀仍精确路由。
	before := len(api.snapshot())
	if _, err := a.GetHistory(context.Background(), "20002", "", 10); err != nil {
		t.Fatalf("GetHistory evicted bare: %v", err)
	}
	after := api.snapshot()
	if len(after) != before+1 || after[before].Action != "get_group_msg_history" ||
		paramString(after[before], "group_id") != "20002" {
		t.Fatalf("evicted bare call = %+v, want get_group_msg_history group_id=20002", after[before:])
	}
	before = len(after)
	if _, err := a.GetHistory(context.Background(), "private:20002", "", 10); err != nil {
		t.Fatalf("GetHistory explicit private: %v", err)
	}
	after = api.snapshot()
	if len(after) != before+1 || after[before].Action != "get_friend_msg_history" ||
		paramString(after[before], "user_id") != "20002" {
		t.Fatalf("explicit private call = %+v, want get_friend_msg_history user_id=20002", after[before:])
	}
	before = len(after)
	if _, err := a.GetHistory(context.Background(), newest, "", 10); err != nil {
		t.Fatalf("GetHistory retained newest: %v", err)
	}
	after = api.snapshot()
	if len(after) != before+1 || after[before].Action != "get_friend_msg_history" ||
		paramString(after[before], "user_id") != newest {
		t.Fatalf("retained newest call = %+v, want get_friend_msg_history user_id=%s", after[before:], newest)
	}
}

func TestOneBotChatScopeCacheTTLExpiryBoundary908(t *testing.T) {
	api := newFakeOneBotAPI(t, func(capturedCall) string {
		return `{"status":"ok","retcode":0,"data":{"messages":[]}}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	a.rememberChatScope("40004", false)

	now = now.Add(chatScopeTTL - time.Second)
	if _, err := a.GetHistory(context.Background(), "40004", "", 0); err != nil {
		t.Fatalf("GetHistory before expiry: %v", err)
	}
	calls := api.callsFor("get_friend_msg_history")
	if len(calls) != 1 || paramString(calls[0], "user_id") != "40004" {
		t.Fatalf("before expiry calls = %+v, want friend/40004", calls)
	}

	now = now.Add(time.Second) // 恰好到达过期边界。
	if _, err := a.GetHistory(context.Background(), "40004", "", 0); err != nil {
		t.Fatalf("GetHistory at expiry: %v", err)
	}
	groupCalls := api.callsFor("get_group_msg_history")
	if len(groupCalls) != 1 || paramString(groupCalls[0], "group_id") != "40004" {
		t.Fatalf("at expiry calls = %+v, want group/40004", groupCalls)
	}
	if got := a.chatScopes.Len(); got != 0 {
		t.Fatalf("chatScopes len after expiry = %d, want 0", got)
	}
}

func TestOneBotChatScopeCacheConcurrent908(t *testing.T) {
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		ListenAddr: "127.0.0.1:0",
		APITimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	const workers = 8
	const perWorker = 300
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range perWorker {
				id := strconv.Itoa(w*perWorker + i + 1)
				group := i%2 == 0
				a.rememberChatScope(id, group)
				_ = a.knownChatScope(id)
				payload := fmt.Sprintf(`{"post_type":"message","message_type":"private","time":1700000000,"message_id":%d,"user_id":%s,"message":[{"type":"text","data":{"text":"x"}}],"sender":{"user_id":%s}}`, i+1, id, id)
				if _, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte(payload)}}); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent scope update: %v", err)
		}
	}
	if got := a.chatScopes.Len(); got > maxChatScopes {
		t.Fatalf("chatScopes len = %d, want <= %d", got, maxChatScopes)
	}
}
