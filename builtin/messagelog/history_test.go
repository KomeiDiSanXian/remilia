package messagelog

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestRecentHistoryReturnsLatestAscending(t *testing.T) {
	eng, host, em := startHost(t, map[string]any{"dir": t.TempDir()})
	for _, item := range []struct{ id, text string }{
		{"h1", "one"},
		{"h2", "two"},
		{"h3", "three"},
	} {
		process(t, eng, em, evID(item.id, item.text, event.GroupRoleMember))
	}
	instance, ok := host.Get("messagelog")
	if !ok {
		t.Fatal("messagelog instance missing")
	}
	plugin := instance.(*Plugin)
	entries, err := plugin.RecentHistory(context.Background(), "g", 2)
	if err != nil {
		t.Fatalf("RecentHistory: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].Text != "two" || entries[1].Text != "three" {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].ChatID != "g" || entries[0].UserID != "u" || entries[0].EventID != "h2" {
		t.Fatalf("entry fields = %+v", entries[0])
	}
	empty, err := plugin.RecentHistory(context.Background(), "g", 0)
	if err != nil || len(empty) != 0 {
		t.Fatalf("zero limit = %+v %v", empty, err)
	}
	missing, err := plugin.RecentHistory(context.Background(), "other", 5)
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing chat = %+v %v", missing, err)
	}
}
