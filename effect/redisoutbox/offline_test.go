package redisoutbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestOfflineConfigValidation(t *testing.T) {
	send := func(context.Context, effect.Effect) error { return nil }
	valid := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "invalid account",
			cfg:  Config{Send: send},
			want: "account",
		},
		{
			name: "account braces",
			cfg: Config{
				Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a{b}"},
				Send:    send,
			},
			want: "must not contain",
		},
		{
			name: "missing send",
			cfg:  Config{Account: valid},
			want: "send func",
		},
		{
			name: "invalid reply policy",
			cfg: Config{
				Account:     valid,
				Send:        send,
				ReplyPolicy: effect.ReplyPolicy("bogus"),
			},
			want: "reply policy",
		},
		{
			name: "pending ttl greater than dedup ttl",
			cfg: Config{
				Account:    valid,
				Send:       send,
				DedupTTL:   time.Minute,
				PendingTTL: time.Hour,
			},
			want: "PendingTTL",
		},
		{
			name: "negative dlq max len",
			cfg: Config{
				Account:   valid,
				Send:      send,
				DLQMaxLen: -1,
			},
			want: "DLQMaxLen",
		},
		{
			name: "instance id pipe",
			cfg: Config{
				Account:    valid,
				Send:       send,
				InstanceID: "bad|id",
			},
			want: "instance id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Open(context.Background(), tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Open error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestParseEntry(t *testing.T) {
	seq, dedup, ok := parseEntry("42|effect:abc")
	if !ok || seq != 42 || dedup != "effect:abc" {
		t.Fatalf("parseEntry valid = %d %q %v", seq, dedup, ok)
	}
	_, dedup, ok = parseEntry("7|a|b")
	if !ok || dedup != "a|b" {
		t.Fatalf("parseEntry with pipe in dedup = %q %v", dedup, ok)
	}
	for _, raw := range []string{"", "42", "|x", "x|", "notnum|dedup", " 1|x"} {
		if _, _, ok := parseEntry(raw); ok {
			t.Fatalf("parseEntry(%q) = ok, want false", raw)
		}
	}
}

func TestToIntConversion(t *testing.T) {
	if toInt(int64(7)) != 7 || toInt(int(6)) != 6 || toInt("5") != 5 ||
		toInt("bad") != 0 || toInt(nil) != 0 || toInt(3.5) != 0 {
		t.Fatal("toInt conversion mismatch")
	}
}

func TestDecodeDeadLetter(t *testing.T) {
	eff := eff(identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, "chat", "d1")
	raw, err := jsonx.Marshal(eff)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	msg := redis.XMessage{
		ID: "100-0",
		Values: map[string]any{
			"dedup":     eff.DedupKey,
			"shard":     eff.ShardKey,
			"error":     "platform down",
			"attempts":  "3",
			"dead_at":   "1700000000000",
			"json":      string(raw),
			"unrelated": "x",
		},
	}
	dl := decodeDeadLetter(msg)
	if dl.StreamID != "100-0" || dl.DedupKey != eff.DedupKey || dl.ShardKey != eff.ShardKey ||
		dl.Error != "platform down" || dl.Attempts != 3 {
		t.Fatalf("decodeDeadLetter = %+v", dl)
	}
	if !dl.DeadAt.Equal(time.UnixMilli(1700000000000)) {
		t.Fatalf("DeadAt = %v", dl.DeadAt)
	}
	if dl.Effect.DedupKey != eff.DedupKey || dl.Effect.ShardKey != eff.ShardKey {
		t.Fatalf("Effect = %+v", dl.Effect)
	}

	// 缺失字段必须是空字符串而不是 "<nil>"；无效 JSON 不 panic，Effect 保持零值。
	empty := decodeDeadLetter(redis.XMessage{ID: "1-0", Values: map[string]any{"json": "{bad"}})
	if empty.DedupKey != "" || empty.ShardKey != "" || empty.Error != "" || empty.Attempts != 0 || !empty.DeadAt.IsZero() {
		t.Fatalf("decodeDeadLetter missing = %+v, want empty fields", empty)
	}
	if empty.Effect.DedupKey != "" || empty.Effect.ID != "" {
		t.Fatalf("decodeDeadLetter invalid json effect = %+v, want zero", empty.Effect)
	}
	// 数值字段与缺失类型容错。
	num := decodeDeadLetter(redis.XMessage{ID: "2-0", Values: map[string]any{
		"dedup": 123, "shard": "s", "attempts": int64(4), "dead_at": int64(0),
	}})
	if num.DedupKey != "123" || num.Attempts != 4 || !num.DeadAt.IsZero() {
		t.Fatalf("decodeDeadLetter numeric = %+v", num)
	}
}

func TestBackoffProgressionAndCap(t *testing.T) {
	o := &Outbox{cfg: Config{RetryDelay: 100 * time.Millisecond, MaxRetryDelay: 250 * time.Millisecond}}
	cases := []struct {
		attempts int64
		want     time.Duration
	}{
		{-1, 100 * time.Millisecond},
		{0, 100 * time.Millisecond},
		{1, 100 * time.Millisecond},
		{2, 200 * time.Millisecond},
		{3, 250 * time.Millisecond},
		{10, 250 * time.Millisecond},
	}
	for _, tc := range cases {
		if got := o.backoff(tc.attempts); got != tc.want {
			t.Fatalf("backoff(%d) = %s, want %s", tc.attempts, got, tc.want)
		}
	}
	// RetryDelay 本身已超过上限时立即截断。
	o2 := &Outbox{cfg: Config{RetryDelay: time.Second, MaxRetryDelay: 100 * time.Millisecond}}
	if got := o2.backoff(1); got != 100*time.Millisecond {
		t.Fatalf("backoff over cap = %s, want 100ms", got)
	}
}

func TestTokenAndKeyHelpers(t *testing.T) {
	o := &Outbox{cfg: Config{InstanceID: "inst"}, prefix: "{a:t:p:a}:ob:"}
	o.SetEpoch(7)
	if o.Epoch() != 7 {
		t.Fatalf("Epoch = %d, want 7", o.Epoch())
	}
	token := o.token()
	parts := strings.Split(token, "|")
	if len(parts) != 3 || parts[0] != "inst" || parts[1] != "7" || len(parts[2]) != 16 {
		t.Fatalf("token = %q, want inst|7|<16 hex>", token)
	}
	if token2 := o.token(); token2 == token {
		t.Fatalf("two tokens collided: %q", token)
	}
	if got := o.listKey("chat/1"); got != "{a:t:p:a}:ob:q:chat/1" {
		t.Fatalf("listKey = %q", got)
	}
	if got := o.turnKey("chat/1"); got != "{a:t:p:a}:ob:turn:chat/1" {
		t.Fatalf("turnKey = %q", got)
	}
	if got := o.epochKey(); got != "{a:t:p:a}:ob:epoch" {
		t.Fatalf("epochKey = %q, want persistent account watermark key", got)
	}
	if got := (&Outbox{prefix: "{a:t:p:a}:ob:"}).Stats(); got.StaleEpoch != 0 {
		t.Fatalf("zero Stats = %+v", got)
	}
	id1 := defaultInstanceID()
	id2 := defaultInstanceID()
	if id1 == "" || id1 == id2 || strings.Contains(id1, "|") {
		t.Fatalf("defaultInstanceID = %q / %q", id1, id2)
	}
}

func TestRequeueEmptyStreamIDOffline(t *testing.T) {
	o := &Outbox{}
	if _, err := o.Requeue(context.Background(), ""); !errors.Is(err, ErrDLQNotFound) {
		t.Fatalf("Requeue empty id = %v, want ErrDLQNotFound", err)
	}
}
