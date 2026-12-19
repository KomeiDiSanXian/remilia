package onebot

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestOneBotPrivateHistoryRoutingFromDecodedChat545 回归 #545：
// Decode 得到的私聊 event.Chat.ID 是裸用户 ID，直接传给 GetHistory/GetMessage
// 必须路由到 get_friend_msg_history，而不是把用户 ID 当 group_id 查询群历史。
func TestOneBotPrivateHistoryRoutingFromDecodedChat545(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		switch c.Action {
		case "get_friend_msg_history":
			return `{"status":"ok","retcode":0,"data":{"messages":[{"message_id":10,"time":1700000000,"user_id":20002,"message":[{"type":"text","data":{"text":"dm"}}],"sender":{"user_id":20002,"nickname":"bob"}}]}}`
		case "get_group_msg_history":
			return `{"status":"ok","retcode":0,"data":{"messages":[{"message_id":11,"time":1700000000,"group_id":30003,"user_id":30004,"message":[{"type":"text","data":{"text":"group"}}],"sender":{"user_id":30004,"nickname":"alice"}}]}}`
		case "get_msg":
			return `{"status":"ok","retcode":0,"data":{"message_id":12,"time":1700000000,"user_id":20002,"message":[{"type":"text","data":{"text":"single"}}],"sender":{"user_id":20002,"nickname":"bob"}}}`
		}
		return ""
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	ctx := context.Background()

	privatePayload := `{"post_type":"message","message_type":"private","sub_type":"friend","time":1700000000,"self_id":10001,"message_id":10,"user_id":20002,"raw_message":"dm","message":[{"type":"text","data":{"text":"dm"}}],"sender":{"user_id":20002,"nickname":"bob"}}`
	privateEv, err := a.Decode(transport.Delivery{Receipt: "r-dm", Raw: transport.RawEvent{Payload: []byte(privatePayload)}})
	if err != nil {
		t.Fatalf("Decode private: %v", err)
	}
	if privateEv.Chat.ID != "20002" || privateEv.Chat.IsGroup || !privateEv.Chat.IsDM {
		t.Fatalf("private chat = %+v, want bare user ID DM", privateEv.Chat)
	}

	history, err := a.GetHistory(ctx, privateEv.Chat.ID, "", 10)
	if err != nil {
		t.Fatalf("GetHistory private bare ID: %v", err)
	}
	if len(history) != 1 || history[0].Chat.ID != "20002" || !history[0].Chat.IsDM ||
		history[0].ID != "onebot:history:10" {
		t.Fatalf("private history = %+v", history)
	}
	friendCalls := api.callsFor("get_friend_msg_history")
	if len(friendCalls) != 1 || paramString(friendCalls[0], "user_id") != "20002" {
		t.Fatalf("friend history calls = %+v", friendCalls)
	}
	if got := api.callsFor("get_group_msg_history"); len(got) != 0 {
		t.Fatalf("bare private chat queried group history: %+v", got)
	}

	// GetMessage 学习到的会话类型也可供后续 GetHistory 使用。
	single, err := a.GetMessage(ctx, privateEv.Chat.ID, "12")
	if err != nil {
		t.Fatalf("GetMessage private: %v", err)
	}
	if single.Chat.ID != "20002" || !single.Chat.IsDM || single.ID != "onebot:history:12" {
		t.Fatalf("GetMessage event = %+v", single)
	}

	groupPayload := `{"post_type":"message","message_type":"group","sub_type":"normal","time":1700000000,"self_id":10001,"message_id":11,"group_id":30003,"user_id":30004,"raw_message":"group","message":[{"type":"text","data":{"text":"group"}}],"sender":{"user_id":30004,"nickname":"alice"}}`
	groupEv, err := a.Decode(transport.Delivery{Receipt: "r-group", Raw: transport.RawEvent{Payload: []byte(groupPayload)}})
	if err != nil {
		t.Fatalf("Decode group: %v", err)
	}
	groupHistory, err := a.GetHistory(ctx, groupEv.Chat.ID, "before-5", 5)
	if err != nil {
		t.Fatalf("GetHistory group: %v", err)
	}
	if len(groupHistory) != 1 || groupHistory[0].Chat.ID != "30003" || !groupHistory[0].Chat.IsGroup {
		t.Fatalf("group history = %+v", groupHistory)
	}
	groupCalls := api.callsFor("get_group_msg_history")
	if len(groupCalls) != 1 || paramString(groupCalls[0], "group_id") != "30003" ||
		paramString(groupCalls[0], "message_seq") != "before-5" || paramString(groupCalls[0], "count") != "5" {
		t.Fatalf("group history calls = %+v", groupCalls)
	}
}

// TestOneBotHistoryExplicitPrefixesAndInvalidInput545 验证显式前缀兼容、未知
// 裸 ID 默认群聊，以及非法 chat ID 返回明确错误而不是静默发错 action。
func TestOneBotHistoryExplicitPrefixesAndInvalidInput545(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		return `{"status":"ok","retcode":0,"data":{"messages":[]}}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	ctx := context.Background()

	if _, err := a.GetHistory(ctx, "private:50007", "", 0); err != nil {
		t.Fatalf("GetHistory explicit private: %v", err)
	}
	if calls := api.callsFor("get_friend_msg_history"); len(calls) != 1 || paramString(calls[0], "user_id") != "50007" {
		t.Fatalf("explicit private calls = %+v", calls)
	}
	if _, err := a.GetHistory(ctx, "50005", "", 0); err != nil {
		t.Fatalf("GetHistory unknown bare ID: %v", err)
	}
	if calls := api.callsFor("get_group_msg_history"); len(calls) != 1 || paramString(calls[0], "group_id") != "50005" {
		t.Fatalf("unknown bare ID calls = %+v", calls)
	}
	if _, err := a.GetHistory(ctx, "group:50006", "", 0); err != nil {
		t.Fatalf("GetHistory explicit group: %v", err)
	}
	if calls := api.callsFor("get_group_msg_history"); len(calls) != 2 || paramString(calls[1], "group_id") != "50006" {
		t.Fatalf("explicit group calls = %+v", calls)
	}

	before := len(api.snapshot())
	for _, bad := range []string{"", "private:", "group:", "not-a-number"} {
		if _, err := a.GetHistory(ctx, bad, "", 0); err == nil || !strings.Contains(err.Error(), "invalid chat id") {
			t.Fatalf("GetHistory(%q) err = %v, want invalid chat id", bad, err)
		}
	}
	if got := len(api.snapshot()); got != before {
		t.Fatalf("invalid chat IDs issued API calls: before=%d after=%d", before, got)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.GetHistory(canceled, "50007", "", 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled GetHistory err = %v, want context.Canceled", err)
	}
}

// TestOneBotHistoryConcurrentDecodeAndRouting545 验证共享适配器上并发
// Decode/GetHistory 不产生数据竞争，且重复查询得到相同稳定 ID/时间。
func TestOneBotHistoryConcurrentDecodeAndRouting545(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		if c.Action == "get_friend_msg_history" {
			return `{"status":"ok","retcode":0,"data":{"messages":[{"message_id":10,"time":1700000000,"user_id":20002,"message":[{"type":"text","data":{"text":"dm"}}],"sender":{"user_id":20002}}]}}`
		}
		return `{"status":"ok","retcode":0,"data":{"messages":[]}}`
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	payload := []byte(`{"post_type":"message","message_type":"private","time":1700000000,"message_id":10,"user_id":20002,"message":[{"type":"text","data":{"text":"dm"}}],"sender":{"user_id":20002}}`)
	if _, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: payload}}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_, err := a.Decode(transport.Delivery{Receipt: "r2", Raw: transport.RawEvent{Payload: payload}})
				errs <- err
				return
			}
			history, err := a.GetHistory(context.Background(), "20002", "", 10)
			if err == nil && (len(history) != 1 || history[0].ID != "onebot:history:10" ||
				history[0].DedupKey == "" || !history[0].OccurredAt.Equal(time.Unix(1700000000, 0))) {
				err = errors.New("unstable history event")
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent history error: %v", err)
		}
	}
}
