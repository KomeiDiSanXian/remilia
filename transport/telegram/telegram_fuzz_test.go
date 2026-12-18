package telegram

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newFuzzTelegramAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "bot"},
		Token:   "fuzz-token",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func FuzzTelegramDecodeWire(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"update_id":1,"message":{"message_id":2,"date":1700000000,"chat":{"id":10,"type":"private"},"from":{"id":20,"first_name":"Alice","username":"alice"},"text":"/start@bot hi"}}`),
		[]byte(`{"update_id":2,"edited_message":{"message_id":3,"date":1700000000,"chat":{"id":-100,"type":"supergroup","title":"G"},"from":{"id":20,"first_name":"Alice"},"text":"edited","caption":"cap","photo":[{"file_id":"f1","file_size":10}]}}`),
		[]byte(`{"update_id":3,"callback_query":{"id":"cb1","from":{"id":20,"first_name":"A"},"message":{"message_id":4,"date":1700000000,"chat":{"id":10,"type":"private"},"text":"x"},"data":"/cmd"}}`),
		[]byte(`{"update_id":4,"my_chat_member":{"chat":{"id":10,"type":"private"},"from":{"id":20,"first_name":"A"},"new_chat_member":{"user":{"id":99,"first_name":"B"},"status":"member"}}}`),
		[]byte(`{"update_id":5,"message":{"message_id":6,"date":1700000000,"chat":{"id":10,"type":"group","title":"G"},"from":{"id":20,"first_name":"A"},"text":"hi @alice","entities":[{"type":"mention","offset":3,"length":6},{"type":"text_mention","offset":0,"length":1,"user":{"id":21,"first_name":"B","username":"bob"}},{"type":"mention","offset":-1,"length":5},{"type":"mention","offset":999,"length":1}]}}`),
		// Boundary entity range: offset+length overflows int; must not panic.
		[]byte(`{"update_id":6,"message":{"message_id":7,"date":1700000000,"chat":{"id":10,"type":"group"},"from":{"id":20,"first_name":"A"},"text":"hi","entities":[{"type":"mention","offset":1,"length":9223372036854775807}]}}`),
		[]byte(`{"update_id":7,"message":{"message_id":8,"date":0,"chat":{"id":0,"type":""},"text":""}}`),
		[]byte(`{"update_id":0}`),
		[]byte(`{"update_id":1,"callback_query":{"id":"cb2","from":{"id":20}}}`),
		[]byte(`{"update_id":1,"my_chat_member":{"new_chat_member":{"status":"left"}}}`),
		[]byte(`{}`),
		[]byte(`null`),
		[]byte(`{`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		a := newFuzzTelegramAdapter(t)
		ev, err := a.Decode(transport.Delivery{
			Receipt: "fuzz-receipt",
			Raw:     transport.RawEvent{Payload: data},
		})
		if err != nil {
			return
		}
		if ev.Schema != event.SchemaVersion || ev.Platform != "telegram" ||
			ev.DedupKey != "fuzz-receipt" || ev.ID == "" || ev.Kind == "" ||
			ev.OccurredAt.IsZero() || ev.ReceivedAt.IsZero() {
			t.Fatalf("Decode accepted payload but produced malformed event: %+v\npayload=%s", ev, data)
		}
	})
}

func FuzzTelegramUTF16Slice(f *testing.F) {
	maxInt := int(^uint(0) >> 1)
	f.Add("hello", 0, 5)
	f.Add("hello", 1, 3)
	f.Add("hello", 2, maxInt)
	f.Add("hello", 1, maxInt)
	f.Add("hello", maxInt, 1)
	f.Add("你好😀world", 1, 3)
	f.Add("", 0, 0)
	f.Add("abc", -1, 2)
	f.Add("abc", 0, -1)
	f.Add("\xff\xfe", 0, 2)
	f.Fuzz(func(t *testing.T, text string, offset, length int) {
		if len(text) > 64<<10 {
			return
		}
		first := utf16Slice(text, offset, length)
		second := utf16Slice(text, offset, length)
		if first != second {
			t.Fatalf("utf16Slice not deterministic for %q [%d:%d]: %q vs %q", text, offset, length, first, second)
		}
		if !utf8.ValidString(first) {
			t.Fatalf("utf16Slice produced invalid UTF-8 for %q [%d:%d]: %q", text, offset, length, first)
		}
	})
}

// TestTelegramUTF16SliceHandlesHugeLength is the deterministic regression for
// the offset+length integer overflow found while fuzzing #403: a huge mention
// length with a non-zero offset wrapped negative and panicked on slicing.
func TestTelegramUTF16SliceHandlesHugeLength(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	cases := []struct {
		name   string
		text   string
		offset int
		length int
		want   string
	}{
		{"huge length from offset 1", "hi", 1, maxInt, "i"},
		{"huge length exactly max", "hello", 2, maxInt, "llo"},
		{"offset at end", "hello", 5, maxInt, ""},
		{"offset beyond end", "hello", 99, 1, ""},
		{"negative offset", "hello", -1, 2, ""},
		{"non-positive length", "hello", 0, 0, ""},
		{"utf16 surrogate pair", "a😀b", 1, 2, "😀"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := utf16Slice(tc.text, tc.offset, tc.length); got != tc.want {
				t.Fatalf("utf16Slice(%q, %d, %d) = %q, want %q", tc.text, tc.offset, tc.length, got, tc.want)
			}
		})
	}
	if got := strings.TrimSpace(utf16Slice("hello", 1, maxInt)); got != "ello" {
		t.Fatalf("trimmed result = %q, want ello", got)
	}
}
