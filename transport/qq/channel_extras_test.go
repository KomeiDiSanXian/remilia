package qq

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newQQExtrasAdapter865(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Adapter, *qqRequestLog830) {
	t.Helper()
	return newQQGroupAdapter830(t, time.Unix(1700000000, 0).UTC(), handler)
}

func decodeBody865(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	return out
}

// #865：在线人数与频道消息设置映射、bool/string 兼容与校验。
func TestQQChannelExtrasOnlineAndSetting865(t *testing.T) {
	ctx := context.Background()
	t.Run("OnlineCount", func(t *testing.T) {
		var escaped string
		a, reqs := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			escaped = r.URL.EscapedPath()
			_, _ = w.Write([]byte(`{"online_nums":42}`))
		})
		n, err := a.GetChannelOnlineCount(ctx, "c/1")
		if err != nil || n != 42 {
			t.Fatalf("GetChannelOnlineCount = %d %v", n, err)
		}
		if escaped != "/channels/c%2F1/online_nums" {
			t.Fatalf("escaped path = %q", escaped)
		}
		if got := qqRequests830(reqs); len(got) != 1 || got[0].Method != http.MethodGet {
			t.Fatalf("requests = %+v", got)
		}
		if _, err := a.GetChannelOnlineCount(ctx, " "); err == nil {
			t.Fatal("empty channel should fail")
		}
	})

	t.Run("MessageSettingBoolAndString", func(t *testing.T) {
		responses := []string{
			`{"disable_create_dm":true,"disable_push_msg":false,"channel_ids":["c1","c2"],"channel_push_max_num":12}`,
			`{"disable_create_dm":"true","disable_push_msg":"0","channel_ids":["c1"],"channel_push_max_num":5}`,
			`{"disable_create_dm":"false","disable_push_msg":"1","channel_ids":[],"channel_push_max_num":0}`,
		}
		var idx atomic.Int32
		a, reqs := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			i := int(idx.Add(1)) - 1
			_, _ = w.Write([]byte(responses[i]))
		})
		want := []transport.GuildMessageSetting{
			{DisableCreateDM: true, DisablePushMsg: false, ChannelIDs: []string{"c1", "c2"}, ChannelPushMaxNum: 12},
			{DisableCreateDM: true, DisablePushMsg: false, ChannelIDs: []string{"c1"}, ChannelPushMaxNum: 5},
			{DisableCreateDM: false, DisablePushMsg: true, ChannelIDs: []string{}, ChannelPushMaxNum: 0},
		}
		for i := range 3 {
			got, err := a.GetGuildMessageSetting(ctx, "g1")
			if err != nil {
				t.Fatalf("GetGuildMessageSetting[%d]: %v", i, err)
			}
			if got.DisableCreateDM != want[i].DisableCreateDM || got.DisablePushMsg != want[i].DisablePushMsg ||
				got.ChannelPushMaxNum != want[i].ChannelPushMaxNum || len(got.ChannelIDs) != len(want[i].ChannelIDs) {
				t.Fatalf("setting[%d] = %+v, want %+v", i, got, want[i])
			}
			if len(want[i].ChannelIDs) > 0 && got.ChannelIDs[0] != want[i].ChannelIDs[0] {
				t.Fatalf("setting[%d] channel_ids = %v", i, got.ChannelIDs)
			}
		}
		gotReqs := qqRequests830(reqs)
		if len(gotReqs) != 3 || gotReqs[0].Path != "/guilds/g1/message/setting" {
			t.Fatalf("setting requests = %+v", gotReqs)
		}
		if _, err := a.GetGuildMessageSetting(ctx, ""); err == nil {
			t.Fatal("empty guild should fail")
		}
	})

	t.Run("MessageSettingErrors", func(t *testing.T) {
		a, _ := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"disable_create_dm":"maybe"}`))
		})
		if _, err := a.GetGuildMessageSetting(ctx, "g1"); err == nil {
			t.Fatal("invalid boolean string should fail")
		}
		b, _ := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		if _, err := b.GetGuildMessageSetting(ctx, "g1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("business err = %v", err)
		}
		if _, err := b.GetChannelOnlineCount(ctx, "c1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("online business err = %v", err)
		}
	})
}

// #865：论坛帖子列表/详情/创建/删除映射、校验与路径转义。
func TestQQForumThreads865(t *testing.T) {
	ctx := context.Background()
	t.Run("ListGetCreateDelete", func(t *testing.T) {
		a, reqs := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && !strings.Contains(r.URL.Path, "/threads/"):
				_, _ = w.Write([]byte(`{
					"threads":[
						{"guild_id":"g1","channel_id":"c1","author_id":"u1","thread_info":{
							"thread_id":"t1","title":"标题1","content":"{\"paragraphs\":[]}","date_time":"2026-01-02T03:04:05+08:00"}},
						{"guild_id":"g1","channel_id":"c1","author_id":"u2"}
					],"is_finish":1
				}`))
			case r.Method == http.MethodGet:
				_, _ = w.Write([]byte(`{"thread":{"guild_id":"g1","channel_id":"c1","author_id":"u1","thread_info":{
					"thread_id":"t 1","title":"详情","content":"markdown","date_time":"2026-01-02T03:04:05Z"}}}`))
			case r.Method == http.MethodPut:
				_, _ = w.Write([]byte(`{"task_id":"task-1","create_time":"1645503180"}`))
			case r.Method == http.MethodDelete:
				w.WriteHeader(http.StatusNoContent)
			}
		})
		threads, finish, err := a.ListForumThreads(ctx, "c1")
		if err != nil || !finish || len(threads) != 2 {
			t.Fatalf("ListForumThreads = %+v finish=%v %v", threads, finish, err)
		}
		if threads[0].GuildID != "g1" || threads[0].ChannelID != "c1" || threads[0].AuthorID != "u1" ||
			threads[0].ThreadID != "t1" || threads[0].Title != "标题1" || threads[0].Content != `{"paragraphs":[]}` ||
			threads[0].DateTime.Format(time.RFC3339) != "2026-01-02T03:04:05+08:00" {
			t.Fatalf("thread[0] = %+v", threads[0])
		}
		if threads[1].ThreadID != "" || threads[1].Title != "" || threads[1].AuthorID != "u2" || !threads[1].DateTime.IsZero() {
			t.Fatalf("thread[1] with missing thread_info = %+v", threads[1])
		}

		detail, err := a.GetForumThread(ctx, "c/1", "t 1")
		if err != nil || detail.ThreadID != "t 1" || detail.Title != "详情" || detail.Content != "markdown" ||
			detail.DateTime.IsZero() {
			t.Fatalf("GetForumThread = %+v %v", detail, err)
		}

		created, err := a.CreateForumThread(ctx, "c1", transport.ForumThreadCreate{
			Title: " 新帖 ", Content: "正文", Format: transport.ForumFormatMarkdown,
		})
		if err != nil || created.TaskID != "task-1" || created.CreateTime.Format(time.RFC3339) != "2022-02-22T04:13:00Z" {
			t.Fatalf("CreateForumThread = %+v %v", created, err)
		}
		if err := a.DeleteForumThread(ctx, "c/1", "t/1"); err != nil {
			t.Fatalf("DeleteForumThread: %v", err)
		}
		got := qqRequests830(reqs)
		if len(got) != 4 {
			t.Fatalf("requests = %d, want 4", len(got))
		}
		if got[1].Method != http.MethodGet || got[1].Path != "/channels/c/1/threads/t 1" {
			t.Fatalf("get thread request = %+v", got[1])
		}
		if got[3].Method != http.MethodDelete || got[3].Path != "/channels/c/1/threads/t/1" {
			t.Fatalf("delete thread request = %+v", got[3])
		}
		createBody := decodeBody865(t, got[2].Body)
		if got[2].Method != http.MethodPut || got[2].Path != "/channels/c1/threads" ||
			createBody["title"] != "新帖" || createBody["content"] != "正文" || createBody["format"] != float64(3) {
			t.Fatalf("create thread request = %+v body=%+v", got[2], createBody)
		}
	})

	t.Run("NumericAndMissingTimeAndFinishBool", func(t *testing.T) {
		var n atomic.Int32
		a, _ := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			switch n.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`{"threads":[],"is_finish":false}`))
			case 2:
				_, _ = w.Write([]byte(`{"task_id":"task-num","create_time":1645503180}`))
			case 3:
				_, _ = w.Write([]byte(`{"task_id":"task-empty","create_time":""}`))
			}
		})
		threads, finish, err := a.ListForumThreads(ctx, "c1")
		if err != nil || finish || len(threads) != 0 {
			t.Fatalf("empty threads = %+v finish=%v %v", threads, finish, err)
		}
		num, err := a.CreateForumThread(ctx, "c1", transport.ForumThreadCreate{Title: "t", Content: "c", Format: transport.ForumFormatText})
		if err != nil || num.CreateTime.Format(time.RFC3339) != "2022-02-22T04:13:00Z" {
			t.Fatalf("numeric create_time = %+v %v", num, err)
		}
		empty, err := a.CreateForumThread(ctx, "c1", transport.ForumThreadCreate{Title: "t", Content: "c", Format: transport.ForumFormatJSON})
		if err != nil || !empty.CreateTime.IsZero() || empty.TaskID != "task-empty" {
			t.Fatalf("empty create_time = %+v %v", empty, err)
		}
	})

	t.Run("ValidationAndErrors", func(t *testing.T) {
		var calls int
		a, reqs := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		if _, _, err := a.ListForumThreads(ctx, " "); err == nil {
			t.Fatal("empty channel list should fail")
		}
		if _, err := a.GetForumThread(ctx, "", "t1"); err == nil {
			t.Fatal("empty channel get should fail")
		}
		if _, err := a.GetForumThread(ctx, "c1", " "); err == nil {
			t.Fatal("empty thread get should fail")
		}
		for _, tc := range []struct {
			channel string
			input   transport.ForumThreadCreate
		}{
			{"", transport.ForumThreadCreate{Title: "t", Content: "c", Format: 1}},
			{"c1", transport.ForumThreadCreate{Title: " ", Content: "c", Format: 1}},
			{"c1", transport.ForumThreadCreate{Title: "t", Content: " ", Format: 1}},
			{"c1", transport.ForumThreadCreate{Title: "t", Content: "c", Format: 0}},
			{"c1", transport.ForumThreadCreate{Title: "t", Content: "c", Format: 5}},
		} {
			if _, err := a.CreateForumThread(ctx, tc.channel, tc.input); err == nil {
				t.Fatalf("invalid create %+v should fail", tc)
			}
		}
		if err := a.DeleteForumThread(ctx, "", "t1"); err == nil {
			t.Fatal("empty channel delete should fail")
		}
		if err := a.DeleteForumThread(ctx, "c1", ""); err == nil {
			t.Fatal("empty thread delete should fail")
		}
		if calls != 0 {
			t.Fatalf("validation sent %d requests", calls)
		}
		if _, _, err := a.ListForumThreads(ctx, "c1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("list business err = %v", err)
		}
		if _, err := a.GetForumThread(ctx, "c1", "t1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("get business err = %v", err)
		}
		if _, err := a.CreateForumThread(ctx, "c1", transport.ForumThreadCreate{Title: "t", Content: "c", Format: 1}); err == nil ||
			!strings.Contains(err.Error(), "40011028") {
			t.Fatalf("create business err = %v", err)
		}
		if err := a.DeleteForumThread(ctx, "c1", "t1"); err == nil || !strings.Contains(err.Error(), "40011028") {
			t.Fatalf("delete business err = %v", err)
		}
		if len(qqRequests830(reqs)) != 4 {
			t.Fatalf("business requests = %d, want 4", len(qqRequests830(reqs)))
		}
	})

	t.Run("InvalidCreateTime", func(t *testing.T) {
		b, _ := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"task_id":"x","create_time":"bad"}`))
		})
		if _, err := b.CreateForumThread(ctx, "c1", transport.ForumThreadCreate{Title: "t", Content: "c", Format: 1}); err == nil {
			t.Fatal("invalid create_time should fail")
		}
	})

	t.Run("Cancel", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		a, _ := newQQExtrasAdapter865(t, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- a.DeleteForumThread(cctx, "c1", "t1") }()
		<-started
		cancel()
		select {
		case err := <-done:
			close(release)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel err = %v", err)
			}
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("DeleteForumThread did not abort after cancel")
		}
	})
}

// #865：论坛/开放论坛/语音成员事件保留原始 Refs 并映射 author_id。
func TestQQForumEventRefs865(t *testing.T) {
	adapter := parityQQAdapter()
	cases := []struct {
		eventType  string
		payload    string
		wantChat   string
		wantSender string
		wantField  string
		check      func(t *testing.T, raw map[string]any)
	}{
		{
			eventType: "FORUM_THREAD_CREATE",
			payload: `{
				"guild_id":"g1","channel_id":"c1","author_id":"u1",
				"thread_info":{"thread_id":"t1","title":"标题","content":"正文","date_time":"2026-01-02T03:04:05+08:00"}
			}`,
			wantChat: "c1", wantSender: "u1", wantField: "thread_info",
			check: func(t *testing.T, raw map[string]any) {
				info, _ := raw["thread_info"].(map[string]any)
				if raw["author_id"] != "u1" || info["thread_id"] != "t1" || info["title"] != "标题" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "FORUM_PUBLISH_AUDIT_RESULT",
			payload: `{
				"guild_id":"g1","channel_id":"c1","author_id":"u2","thread_id":"t1","post_id":"p1","reply_id":"r1",
				"type":2,"result":1,"err_msg":"敏感词"
			}`,
			wantChat: "c1", wantSender: "u2", wantField: "err_msg",
			check: func(t *testing.T, raw map[string]any) {
				if raw["type"] != float64(2) || raw["result"] != float64(1) || raw["err_msg"] != "敏感词" ||
					raw["post_id"] != "p1" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "OPEN_FORUM_THREAD_CREATE",
			payload:   `{"guild_id":"g1","channel_id":"c1","author_id":"u3"}`,
			wantChat:  "c1", wantSender: "u3", wantField: "guild_id",
			check: func(t *testing.T, raw map[string]any) {
				if raw["guild_id"] != "g1" || raw["author_id"] != "u3" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "OPEN_FORUM_REPLY_DELETE",
			payload:   `{"guild_id":"g1","channel_id":"c1","author_id":"u4"}`,
			wantChat:  "c1", wantSender: "u4", wantField: "channel_id",
			check: func(t *testing.T, raw map[string]any) {
				if raw["channel_id"] != "c1" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "AUDIO_OR_LIVE_CHANNEL_MEMBER_ENTER",
			payload:   `{"guild_id":"g1","channel_id":"c1","channel_type":2,"user_id":"u5"}`,
			wantChat:  "c1", wantSender: "", wantField: "channel_type",
			check: func(t *testing.T, raw map[string]any) {
				if raw["channel_type"] != float64(2) || raw["user_id"] != "u5" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "AUDIO_OR_LIVE_CHANNEL_MEMBER_EXIT",
			payload:   `{"guild_id":"g1","channel_id":"c1","channel_type":5,"user_id":"u6"}`,
			wantChat:  "c1", wantSender: "", wantField: "user_id",
			check: func(t *testing.T, raw map[string]any) {
				if raw["user_id"] != "u6" || raw["channel_type"] != float64(5) {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.eventType, func(t *testing.T) {
			ev, err := adapter.Decode(transport.Delivery{
				Receipt: "r-forum-865",
				Raw: transport.RawEvent{
					Payload: []byte(tc.payload),
					Headers: map[string]string{"t": tc.eventType, "id": "evt-forum-865"},
				},
			})
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if ev.Chat.ID != tc.wantChat || ev.Sender.ID != tc.wantSender || ev.Kind != event.KindNotice {
				t.Fatalf("event = %+v", ev)
			}
			rawJSON, ok := ev.Refs[RefEventData]
			if !ok {
				t.Fatalf("missing %s ref: %+v", RefEventData, ev.Refs)
			}
			var raw map[string]any
			if err := jsonx.Unmarshal(rawJSON, &raw); err != nil {
				t.Fatalf("raw refs %s: %v", rawJSON, err)
			}
			if _, ok := raw[tc.wantField]; !ok {
				t.Fatalf("missing field %q in %+v", tc.wantField, raw)
			}
			tc.check(t, raw)
			// 重复 Decode 稳定。
			ev2, err := adapter.Decode(transport.Delivery{
				Receipt: "r-forum-865",
				Raw:     transport.RawEvent{Payload: []byte(tc.payload), Headers: map[string]string{"t": tc.eventType, "id": "evt"}},
			})
			if err != nil || string(ev2.Refs[RefEventData]) != string(ev.Refs[RefEventData]) {
				t.Fatalf("unstable refs: %v / %s", err, ev2.Refs[RefEventData])
			}
		})
	}

	// DLQ 脱敏剥离 Refs。
	ev, err := adapter.Decode(transport.Delivery{
		Receipt: "r-forum-dlq",
		Raw: transport.RawEvent{
			Payload: []byte(`{"guild_id":"g1","channel_id":"c1","author_id":"u1","secret":"SECRET-FORUM-865"}`),
			Headers: map[string]string{"t": "OPEN_FORUM_THREAD_CREATE"},
		},
	})
	if err != nil {
		t.Fatalf("Decode dlq: %v", err)
	}
	redacted := dlq.RedactEvent(ev)
	if redacted.Refs != nil {
		t.Fatalf("redacted refs = %+v", redacted.Refs)
	}
	raw, _ := jsonx.Marshal(redacted)
	if strings.Contains(string(raw), "SECRET-FORUM-865") {
		t.Fatalf("redacted event leaked raw field: %s", raw)
	}
}
