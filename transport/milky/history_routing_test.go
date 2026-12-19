package milky

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func decodeHistoryParams(t *testing.T, raw []byte) (scene string, peerID int64) {
	t.Helper()
	var body struct {
		MessageScene string `json:"message_scene"`
		PeerID       int64  `json:"peer_id"`
	}
	if err := jsonx.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode params: %v (%s)", err, raw)
	}
	return body.MessageScene, body.PeerID
}

// TestMilkyPrivateHistoryRoutingFromDecodedChat545 回归 #545：
// Decode 得到的私聊 event.Chat.ID 是裸 peer_id，直接调用 GetMessage/GetHistory
// 必须使用 message_scene=friend，而不是默认 group。
func TestMilkyPrivateHistoryRoutingFromDecodedChat545(t *testing.T) {
	a, calls := newMilkyFixture(t, map[string]string{
		"get_history_messages": okData(`{"messages":[{"message_scene":"friend","peer_id":30003,"message_seq":9,"sender_id":30003,"time":1700000000,"segments":[{"type":"text","data":{"text":"dm"}}]}]}`),
		"get_message":          okData(`{"message_scene":"friend","peer_id":30003,"message_seq":9,"sender_id":30003,"time":1700000000,"segments":[{"type":"text","data":{"text":"dm"}}]}`),
	})
	ctx := context.Background()
	payload := `{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"friend","peer_id":30003,"message_seq":9,"sender_id":30003,"segments":[{"type":"text","data":{"text":"dm"}}]}}`
	ev, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte(payload)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Chat.ID != "30003" || ev.Chat.IsGroup || !ev.Chat.IsDM {
		t.Fatalf("chat = %+v, want bare private chat ID", ev.Chat)
	}

	history, err := a.GetHistory(ctx, ev.Chat.ID, "", 10)
	if err != nil {
		t.Fatalf("GetHistory private bare ID: %v", err)
	}
	if len(history) != 1 || history[0].Chat.ID != "30003" || !history[0].Chat.IsDM {
		t.Fatalf("history = %+v", history)
	}
	scene, peerID := decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "friend" || peerID != 30003 {
		t.Fatalf("get_history_messages params = scene %q peer %d, want friend/30003", scene, peerID)
	}

	msg, err := a.GetMessage(ctx, ev.Chat.ID, "9")
	if err != nil {
		t.Fatalf("GetMessage private bare ID: %v", err)
	}
	if msg.Chat.ID != "30003" || !msg.Chat.IsDM || msg.NativeID != "9" {
		t.Fatalf("GetMessage = %+v", msg)
	}
	scene, peerID = decodeHistoryParams(t, calls.last(t, "get_message"))
	if scene != "friend" || peerID != 30003 {
		t.Fatalf("get_message params = scene %q peer %d, want friend/30003", scene, peerID)
	}

	// 群聊裸 ID 继续使用 group。
	groupPayload := `{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":10,"sender_id":30003,"segments":[{"type":"text","data":{"text":"hi"}}]}}`
	groupEv, err := a.Decode(transport.Delivery{Receipt: "rg", Raw: transport.RawEvent{Payload: []byte(groupPayload)}})
	if err != nil {
		t.Fatalf("Decode group: %v", err)
	}
	if _, err := a.GetHistory(ctx, groupEv.Chat.ID, "", 0); err != nil {
		t.Fatalf("GetHistory group: %v", err)
	}
	scene, peerID = decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "group" || peerID != 20002 {
		t.Fatalf("group history params = scene %q peer %d, want group/20002", scene, peerID)
	}

	// temp 私聊场景保留 temp。
	tempPayload := `{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"temp","peer_id":40004,"message_seq":11,"sender_id":40004,"segments":[{"type":"text","data":{"text":"tmp"}}]}}`
	tempEv, err := a.Decode(transport.Delivery{Receipt: "rt", Raw: transport.RawEvent{Payload: []byte(tempPayload)}})
	if err != nil {
		t.Fatalf("Decode temp: %v", err)
	}
	if _, err := a.GetHistory(ctx, tempEv.Chat.ID, "", 0); err != nil {
		t.Fatalf("GetHistory temp: %v", err)
	}
	scene, peerID = decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "temp" || peerID != 40004 {
		t.Fatalf("temp history params = scene %q peer %d, want temp/40004", scene, peerID)
	}
}

// TestMilkyHistoryExplicitPrefixesAndInvalidInput545 验证显式 private:/group:
// 前缀兼容、未知裸 ID 默认 group，以及非法 chat ID 返回明确错误。
func TestMilkyHistoryExplicitPrefixesAndInvalidInput545(t *testing.T) {
	a, calls := newMilkyFixture(t, map[string]string{
		"get_history_messages": okData(`{"messages":[]}`),
		"get_message":          okData(`{"message_scene":"group","peer_id":1,"message_seq":1,"sender_id":2,"time":1700000000,"segments":[]}`),
	})
	ctx := context.Background()

	if _, err := a.GetHistory(ctx, "private:50007", "", 0); err != nil {
		t.Fatalf("GetHistory private: %v", err)
	}
	scene, peerID := decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "friend" || peerID != 50007 {
		t.Fatalf("private history params = scene %q peer %d", scene, peerID)
	}
	if _, err := a.GetHistory(ctx, "50005", "", 0); err != nil {
		t.Fatalf("GetHistory unknown bare: %v", err)
	}
	scene, peerID = decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "group" || peerID != 50005 {
		t.Fatalf("unknown bare history params = scene %q peer %d, want group/50005", scene, peerID)
	}
	if _, err := a.GetHistory(ctx, "group:50006", "", 0); err != nil {
		t.Fatalf("GetHistory group prefix: %v", err)
	}
	scene, peerID = decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "group" || peerID != 50006 {
		t.Fatalf("group prefix params = scene %q peer %d", scene, peerID)
	}

	before := calls.count("get_history_messages")
	beforeMsg := calls.count("get_message")
	for _, bad := range []string{"", "private:", "group:", "abc", "0"} {
		if _, err := a.GetHistory(ctx, bad, "", 0); err == nil || !strings.Contains(err.Error(), "invalid chat id") {
			t.Fatalf("GetHistory(%q) err = %v, want invalid chat id", bad, err)
		}
	}
	if calls.count("get_history_messages") != before {
		t.Fatal("invalid chat IDs issued history API calls")
	}
	for _, bad := range []string{"", "private:", "abc"} {
		if _, err := a.GetMessage(ctx, bad, "1"); err == nil || !strings.Contains(err.Error(), "invalid chat id") {
			t.Fatalf("GetMessage(%q) err = %v, want invalid chat id", bad, err)
		}
	}
	if calls.count("get_message") != beforeMsg {
		t.Fatal("invalid chat IDs issued get_message API calls")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.GetHistory(canceled, "50007", "", 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled GetHistory err = %v, want context.Canceled", err)
	}
}

// TestMilkyHistoryConcurrentCalls545 验证共享适配器并发 GetHistory/GetMessage
// 在 -race 下安全且历史 ID/DedupKey 稳定唯一。
func TestMilkyHistoryConcurrentCalls545(t *testing.T) {
	a, _ := newMilkyFixture(t, map[string]string{
		"get_history_messages": okData(`{"messages":[{"message_scene":"friend","peer_id":30003,"message_seq":9,"sender_id":30003,"time":1700000000,"segments":[{"type":"text","data":{"text":"dm"}}]}]}`),
		"get_message":          okData(`{"message_scene":"friend","peer_id":30003,"message_seq":9,"sender_id":30003,"time":1700000000,"segments":[{"type":"text","data":{"text":"dm"}}]}`),
	})
	payload := `{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"friend","peer_id":30003,"message_seq":9,"sender_id":30003,"segments":[{"type":"text","data":{"text":"dm"}}]}}`
	if _, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte(payload)}}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	const workers = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				history, err := a.GetHistory(context.Background(), "30003", "", 10)
				if err != nil {
					errs <- err
					return
				}
				if len(history) != 1 || history[0].ID != "milky:history:9" || history[0].DedupKey == "" {
					errs <- errors.New("unstable milky history event")
				}
				return
			}
			msg, err := a.GetMessage(context.Background(), "30003", "9")
			if err != nil {
				errs <- err
				return
			}
			if msg.Chat.ID != "30003" || !msg.Chat.IsDM || msg.ID != "milky:history:9" {
				errs <- errors.New("unstable milky GetMessage event")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Milky history error: %v", err)
		}
	}
}
