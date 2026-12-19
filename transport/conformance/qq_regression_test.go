package conformance_test

// qq_regression_test.go 锁定 #592 与 #595 的平台组件契约：
//   - QQ 被动回复同一 Effect 重复编码必须复用 msg_seq，不同 Effect 递增；
//   - QQ 群成员分页游标必须转义原样往返，游标循环必须返回 typed error。
//
// 只使用本地 httptest mock，不访问真实平台 API。

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
)

func qqConformanceAccount() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"}
}

func qqConformanceMemberPage(t *testing.T, w http.ResponseWriter, memberID, next string) {
	t.Helper()
	payload, err := jsonx.Marshal(map[string]any{
		"members":     []map[string]any{{"member_openid": memberID, "username": memberID}},
		"next_cursor": next,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(payload)
}

// TestQQPassiveReplyEncodeIsIdempotent592 校验 #592 组件契约：同一 Effect
// 被 outbox/网络重试重复编码时 msg_id+msg_seq 与完整 payload 不变。
func TestQQPassiveReplyEncodeIsIdempotent592(t *testing.T) {
	adapter, err := qq.New(qq.Config{
		Account:   qqConformanceAccount(),
		AppID:     "conformance-app",
		AppSecret: "conformance-secret",
		Mode:      "ws",
	})
	if err != nil {
		t.Fatalf("qq.New: %v", err)
	}
	payload := []byte(`{"op":0,"id":"evt-592","t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-592",` +
		`"content":"<@!bot> ping","timestamp":"2026-12-19T00:00:00Z","group_openid":"g1",` +
		`"author":{"member_openid":"u1"}}}`)
	delivery := transport.Delivery{
		Receipt: transport.Receipt("conformance-qq-592"),
		Raw:     transport.RawEvent{Payload: payload},
	}
	if _, err := adapter.Decode(delivery); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	eff := effect.Effect{
		ID:       "eff-592-a",
		DedupKey: "effect:592:a",
		ShardKey: "shard:g1",
		Action:   effect.ActionSend,
		ReplyTo:  string(delivery.Receipt),
		Chat:     event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}},
		},
	}
	decodeSeq := func(cmd transport.RawCommand) (string, uint64) {
		t.Helper()
		var call struct {
			Params struct {
				MsgID  string `json:"msg_id"`
				MsgSeq uint64 `json:"msg_seq"`
			} `json:"params"`
		}
		if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
			t.Fatalf("decode payload %s: %v", cmd.Payload, err)
		}
		return call.Params.MsgID, call.Params.MsgSeq
	}

	first, err := adapter.Encode(eff)
	if err != nil {
		t.Fatalf("Encode first: %v", err)
	}
	second, err := adapter.Encode(eff)
	if err != nil {
		t.Fatalf("Encode retry: %v", err)
	}
	if !bytes.Equal(first.Payload, second.Payload) {
		t.Fatalf("same effect retry payload changed:\nfirst  = %s\nsecond = %s", first.Payload, second.Payload)
	}
	msgID, seq := decodeSeq(first)
	if msgID != "msg-592" || seq != 1 {
		t.Fatalf("passive reply = msg_id %q seq %d, want msg-592/1", msgID, seq)
	}
	if _, retrySeq := decodeSeq(second); retrySeq != seq {
		t.Fatalf("retry msg_seq = %d, want %d", retrySeq, seq)
	}

	distinct := eff
	distinct.ID = "eff-592-b"
	distinct.DedupKey = "effect:592:b"
	other, err := adapter.Encode(distinct)
	if err != nil {
		t.Fatalf("Encode distinct: %v", err)
	}
	if _, otherSeq := decodeSeq(other); otherSeq != 2 {
		t.Fatalf("distinct effect msg_seq = %d, want 2", otherSeq)
	}
}

// TestQQGroupMemberPaginationCursorAndBounds595 校验 #595 组件契约：
// 特殊字符游标转义后原样往返，非相邻游标循环在有界请求内返回 typed error。
func TestQQGroupMemberPaginationCursorAndBounds595(t *testing.T) {
	t.Run("special-cursor-multipage", func(t *testing.T) {
		const (
			firstCursor  = "a+b/c=="
			secondCursor = "x&y=1 /?#%"
		)
		var (
			mu      sync.Mutex
			queries []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
				_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
				return
			}
			if r.URL.Path != "/v2/groups/g1/members" {
				http.NotFound(w, r)
				return
			}
			cursor := r.URL.Query().Get("cursor")
			mu.Lock()
			queries = append(queries, r.URL.RawQuery)
			mu.Unlock()
			switch cursor {
			case "":
				qqConformanceMemberPage(t, w, "u1", firstCursor)
			case firstCursor:
				if want := "cursor=" + url.QueryEscape(firstCursor); r.URL.RawQuery != want {
					http.Error(w, "cursor not escaped: "+r.URL.RawQuery, http.StatusBadRequest)
					return
				}
				qqConformanceMemberPage(t, w, "u2", secondCursor)
			case secondCursor:
				if want := "cursor=" + url.QueryEscape(secondCursor); r.URL.RawQuery != want {
					http.Error(w, "cursor not escaped: "+r.URL.RawQuery, http.StatusBadRequest)
					return
				}
				qqConformanceMemberPage(t, w, "u3", "")
			default:
				http.Error(w, "unexpected cursor: "+cursor, http.StatusBadRequest)
			}
		}))
		t.Cleanup(srv.Close)

		adapter, err := qq.New(qq.Config{
			Account:    qqConformanceAccount(),
			AppID:      "conformance-app",
			AppSecret:  "conformance-secret",
			BaseURL:    srv.URL,
			TokenURL:   srv.URL + "/app/getAppAccessToken",
			ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("qq.New: %v", err)
		}
		provider, ok := any(adapter).(transport.GroupInfoProvider)
		if !ok {
			t.Fatal("qq adapter does not implement transport.GroupInfoProvider")
		}
		members, err := provider.GetGroupMemberList(context.Background(), "g1")
		if err != nil {
			t.Fatalf("GetGroupMemberList: %v", err)
		}
		if len(members) != 3 || members[0].UserID != "u1" || members[1].UserID != "u2" || members[2].UserID != "u3" {
			t.Fatalf("members = %+v, want u1,u2,u3 in order", members)
		}
		mu.Lock()
		gotQueries := append([]string(nil), queries...)
		mu.Unlock()
		if len(gotQueries) != 3 {
			t.Fatalf("member requests = %d, want 3: %v", len(gotQueries), gotQueries)
		}
		if gotQueries[1] != "cursor="+url.QueryEscape(firstCursor) || gotQueries[2] != "cursor="+url.QueryEscape(secondCursor) {
			t.Fatalf("cursor queries = %v, want escaped cursors", gotQueries)
		}
	})

	t.Run("cycle-returns-typed-error", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
				_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
				return
			}
			n := calls.Add(1)
			if n > 10 {
				http.Error(w, "unbounded pagination guard", http.StatusInternalServerError)
				return
			}
			switch r.URL.Query().Get("cursor") {
			case "":
				qqConformanceMemberPage(t, w, "u0", "A")
			case "A":
				qqConformanceMemberPage(t, w, "u1", "B")
			case "B":
				qqConformanceMemberPage(t, w, "u2", "A")
			default:
				qqConformanceMemberPage(t, w, "u?", "")
			}
		}))
		t.Cleanup(srv.Close)

		adapter, err := qq.New(qq.Config{
			Account:    qqConformanceAccount(),
			AppID:      "conformance-app",
			AppSecret:  "conformance-secret",
			BaseURL:    srv.URL,
			TokenURL:   srv.URL + "/app/getAppAccessToken",
			ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("qq.New: %v", err)
		}
		provider, ok := any(adapter).(transport.GroupInfoProvider)
		if !ok {
			t.Fatal("qq adapter does not implement transport.GroupInfoProvider")
		}
		_, err = provider.GetGroupMemberList(context.Background(), "g1")
		if !errors.Is(err, qq.ErrGroupMemberListCycle) {
			t.Fatalf("GetGroupMemberList err = %v, want ErrGroupMemberListCycle", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("member requests = %d, want 3", got)
		}
	})
}
