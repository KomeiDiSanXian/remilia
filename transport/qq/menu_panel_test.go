package qq

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// #843：全局自定义菜单读取/设置与校验。
func TestQQMenuManager843(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	t.Run("GetSet", func(t *testing.T) {
		a, log := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/menu" {
				http.NotFound(w, r)
				return
			}
			switch r.Method {
			case http.MethodGet:
				_, _ = w.Write([]byte(`{"version":2,"menu":{"items":[
					{"type":"send_message","name":"帮助","send_message":"/help"},
					{"type":"link","name":"官网","link":"https://example.com"},
					{"type":"menu","name":"更多","sub_menu_items":[{"type":"send_message","name":"设置","send_message":"/settings"}]},
					{"type":"switch","name":"搜索","switch":{"switch_id":"search","default":true}}
				]}}`))
			case http.MethodPut:
				_, _ = w.Write([]byte(`{"version":3}`))
			}
		})
		state, err := a.GetBotMenu(context.Background())
		if err != nil || state.Version != 2 || state.Menu == nil || len(state.Menu.Items) != 4 ||
			state.Menu.Items[0].SendMessage != "/help" || state.Menu.Items[2].SubMenuItems[0].Name != "设置" ||
			state.Menu.Items[3].Switch == nil || !state.Menu.Items[3].Switch.Default {
			t.Fatalf("GetBotMenu = %+v %v", state, err)
		}
		version, err := a.SetBotMenu(context.Background(), transport.BotMenu{Items: []transport.BotMenuItem{
			{Name: "帮助", Type: "send_message", SendMessage: "/help"},
			{Name: "官网", Type: "link", Link: "https://example.com"},
			{Name: "更多", Type: "menu", SubMenuItems: []transport.BotSubMenuItem{{Name: "设置", Type: "send_message", SendMessage: "/settings"}}},
			{Name: "搜索", Type: "switch", Switch: &transport.BotMenuSwitch{SwitchID: "search", Default: true}},
		}})
		if err != nil || version != 3 {
			t.Fatalf("SetBotMenu = %d %v", version, err)
		}
		got := log.snapshot()
		if len(got) != 2 || got[1].Method != http.MethodPut || got[1].Path != "/v2/menu" {
			t.Fatalf("requests = %+v", got)
		}
		var body struct {
			Menu struct {
				Items []map[string]any `json:"items"`
			} `json:"menu"`
		}
		if err := jsonx.Unmarshal(got[1].Body, &body); err != nil || len(body.Menu.Items) != 4 {
			t.Fatalf("set body = %s %v", got[1].Body, err)
		}
	})

	t.Run("ValidationNoRequests", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{}`))
		})
		cases := []transport.BotMenu{
			{Items: make([]transport.BotMenuItem, maxBotMenuItems+1)},
			{Items: []transport.BotMenuItem{{Name: "x", Type: "bad"}}},
			{Items: []transport.BotMenuItem{{Name: "x", Type: "link", Link: "http://bad"}}},
			{Items: []transport.BotMenuItem{{Name: "x", Type: "switch"}}},
			{Items: []transport.BotMenuItem{{Name: "x", Type: "menu"}}},
			{Items: []transport.BotMenuItem{{Name: "x", Type: "menu", SubMenuItems: []transport.BotSubMenuItem{
				{Name: "a", Type: "menu"},
			}}}},
			{Items: []transport.BotMenuItem{{Name: "x", Type: "send_message", SendMessage: "/x", SubMenuItems: []transport.BotSubMenuItem{{Name: "a", Type: "send_message", SendMessage: "/a"}}}}},
		}
		for i, menu := range cases {
			if _, err := a.SetBotMenu(context.Background(), menu); err == nil {
				t.Fatalf("case %d: SetBotMenu should fail", i)
			}
		}
		if calls.Load() != 0 {
			t.Fatalf("validation sent %d requests", calls.Load())
		}
	})
}

// #843：指令面板列表分页、CRUD、关联对象与参数校验。
func TestQQPanelManager843(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	const cursor = "p+cursor=="
	t.Run("CRUDAndList", func(t *testing.T) {
		a, log := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v2/panels":
				if r.URL.Query().Get("scope") != "group" {
					http.Error(w, "scope missing", http.StatusBadRequest)
					return
				}
				if r.URL.Query().Get("cursor") == "" {
					_, _ = w.Write([]byte(`{"records":[{
						"panel_id":"p1","scope":"group","target_type":"specific",
						"panel":{"items":[{"type":"command","name":"签到","desc":"每日签到"}],"remark":"r"},
						"created_at":"2026-08-05T15:30:16+08:00","updated_at":"2026-08-05T15:45:28+08:00",
						"version":1,"group_openids":["g1"]
					}],"next_cursor":"` + cursor + `","is_end":false}`))
					return
				}
				if r.URL.Query().Get("cursor") != cursor {
					http.Error(w, "cursor not escaped", http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"records":[{
					"panel_id":"p2","scope":"group","target_type":"all",
					"panel":{"items":[]},"version":2
				}],"next_cursor":"","is_end":true}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v2/panels":
				_, _ = w.Write([]byte(`{"panel_id":"p-new"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v2/panels/p-new":
				_, _ = w.Write([]byte(`{"panel_id":"p-new","scope":"group","target_type":"specific",
					"panel":{"items":[{"type":"link","name":"官网","link":"https://example.com","only_admin":true}]},
					"version":1,"group_openids":["g2"]}`))
			case r.Method == http.MethodPut && r.URL.Path == "/v2/panels/p-new":
				_, _ = w.Write([]byte(`{"version":2}`))
			case r.Method == http.MethodPut && r.URL.Path == "/v2/panels/p-new/target":
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/v2/panels/p-new":
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		})
		list, err := a.ListCommandPanels(context.Background(), "group")
		if err != nil || len(list) != 2 || list[0].ID != "p1" || list[0].TargetType != "specific" ||
			len(list[0].GroupOpenIDs) != 1 || list[0].CreatedAt.IsZero() || list[0].UpdatedAt.IsZero() ||
			list[0].Panel.Remark != "r" || list[1].ID != "p2" || list[1].Version != 2 {
			t.Fatalf("ListCommandPanels = %+v %v", list, err)
		}
		panel := transport.CommandPanel{Items: []transport.CommandPanelItem{{Type: "command", Name: "签到", Desc: "每日签到"}}, Remark: "r"}
		id, err := a.CreateCommandPanel(context.Background(), transport.CommandPanelCreate{
			Scope: "group", TargetType: "specific", GroupOpenIDs: []string{"g2"}, Panel: panel,
		})
		if err != nil || id != "p-new" {
			t.Fatalf("CreateCommandPanel = %q %v", id, err)
		}
		gotPanel, err := a.GetCommandPanel(context.Background(), "p-new")
		if err != nil || gotPanel.ID != "p-new" || len(gotPanel.Panel.Items) != 1 ||
			gotPanel.Panel.Items[0].Type != "link" || !gotPanel.Panel.Items[0].OnlyAdmin ||
			len(gotPanel.GroupOpenIDs) != 1 {
			t.Fatalf("GetCommandPanel = %+v %v", gotPanel, err)
		}
		ver, err := a.UpdateCommandPanel(context.Background(), "p-new", transport.CommandPanel{
			Items: []transport.CommandPanelItem{{Type: "command", Name: "新指令"}}, Remark: "更新",
		})
		if err != nil || ver != 2 {
			t.Fatalf("UpdateCommandPanel = %d %v", ver, err)
		}
		if err := a.UpdateCommandPanelTargets(context.Background(), "p-new", transport.CommandPanelTargetPatch{
			Add: true, GroupOpenIDs: []string{"g3"},
		}); err != nil {
			t.Fatalf("UpdateTargets add: %v", err)
		}
		if err := a.UpdateCommandPanelTargets(context.Background(), "p-new", transport.CommandPanelTargetPatch{
			Add: false, GroupOpenIDs: []string{"g3"},
		}); err != nil {
			t.Fatalf("UpdateTargets del: %v", err)
		}
		if err := a.DeleteCommandPanel(context.Background(), "p-new"); err != nil {
			t.Fatalf("DeleteCommandPanel: %v", err)
		}
		reqs := log.snapshot()
		// 1 GET page1 + 1 GET page2 + POST create + GET detail + PUT update + 2 PUT target + DELETE = 8.
		if len(reqs) != 8 {
			t.Fatalf("requests = %d, want 8: %+v", len(reqs), reqs)
		}
		var createBody map[string]any
		_ = jsonx.Unmarshal(reqs[2].Body, &createBody)
		if createBody["scope"] != "group" || createBody["target_type"] != "specific" ||
			createBody["group_openids"].([]any)[0] != "g2" || createBody["panel"] == nil {
			t.Fatalf("create body = %+v", createBody)
		}
		var targetBody map[string]any
		_ = jsonx.Unmarshal(reqs[5].Body, &targetBody)
		if targetBody["op"] != "add" || targetBody["group_openids"].([]any)[0] != "g3" {
			t.Fatalf("target body = %+v", targetBody)
		}
	})

	t.Run("ValidationNoRequests", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{}`))
		})
		ctx := context.Background()
		if _, err := a.ListCommandPanels(ctx, "bad"); err == nil {
			t.Fatal("bad scope should fail")
		}
		if _, err := a.CreateCommandPanel(ctx, transport.CommandPanelCreate{Scope: "bad", Panel: transport.CommandPanel{}}); err == nil {
			t.Fatal("bad create scope should fail")
		}
		if _, err := a.CreateCommandPanel(ctx, transport.CommandPanelCreate{Scope: "channel", TargetType: "specific", Panel: transport.CommandPanel{}}); err == nil {
			t.Fatal("channel specific should fail")
		}
		if _, err := a.CreateCommandPanel(ctx, transport.CommandPanelCreate{Scope: "c2c", TargetType: "specific", GroupOpenIDs: []string{"g1"}, Panel: transport.CommandPanel{}}); err == nil {
			t.Fatal("c2c group targets should fail")
		}
		if _, err := a.CreateCommandPanel(ctx, transport.CommandPanelCreate{Scope: "c2c", Panel: transport.CommandPanel{
			Items: []transport.CommandPanelItem{{Type: "link", Link: "http://bad"}},
		}}); err == nil {
			t.Fatal("non-https link should fail")
		}
		if _, err := a.CreateCommandPanel(ctx, transport.CommandPanelCreate{Scope: "c2c", Panel: transport.CommandPanel{
			Items: make([]transport.CommandPanelItem, maxPanelItems+1),
		}}); err == nil {
			t.Fatal("too many panel items should fail")
		}
		if _, err := a.GetCommandPanel(ctx, ""); err == nil {
			t.Fatal("empty panel id get should fail")
		}
		if _, err := a.UpdateCommandPanel(ctx, "p1", transport.CommandPanel{Items: []transport.CommandPanelItem{{Type: "bad"}}}); err == nil {
			t.Fatal("bad update item type should fail")
		}
		if err := a.DeleteCommandPanel(ctx, " "); err == nil {
			t.Fatal("empty panel id delete should fail")
		}
		if err := a.UpdateCommandPanelTargets(ctx, "p1", transport.CommandPanelTargetPatch{}); err == nil {
			t.Fatal("empty target patch should fail")
		}
		if err := a.UpdateCommandPanelTargets(ctx, "p1", transport.CommandPanelTargetPatch{
			Add: true, UserOpenIDs: []string{"u"}, GroupOpenIDs: []string{"g"},
		}); err == nil {
			t.Fatal("both target forms should fail")
		}
		if calls.Load() != 0 {
			t.Fatalf("validation sent %d requests", calls.Load())
		}
	})

	t.Run("ListCycleAndCancel", func(t *testing.T) {
		var calls atomic.Int32
		a, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n > 4 {
				http.Error(w, "unbounded", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"records":[],"next_cursor":"A"}`))
		})
		if _, err := a.ListCommandPanels(context.Background(), "c2c"); !errors.Is(err, ErrGroupListCycle) {
			t.Fatalf("cycle err = %v, want ErrGroupListCycle", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}

		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		releaseFn := func() { once.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		b, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("cursor") == "" {
				_, _ = w.Write([]byte(`{"records":[],"next_cursor":"next"}`))
				return
			}
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := b.ListCommandPanels(ctx, "c2c")
			done <- err
		}()
		<-started
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel err = %v, want context.Canceled", err)
			}
			releaseFn()
		case <-time.After(5 * time.Second):
			t.Fatal("ListCommandPanels did not abort")
		}
	})
}
