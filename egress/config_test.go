package egress

import (
	"strings"
	"testing"
	"time"
)

func validSubscription(name string) Subscription {
	return Subscription{
		Name:    name,
		URL:     "https://hooks.example.com/remilia",
		Secret:  "current-secret",
		Timeout: time.Second,
		Retry: RetryPolicy{
			Max:        3,
			Backoff:    time.Millisecond,
			MaxBackoff: time.Second,
		},
	}
}

func TestConfigNormalizeDefaults(t *testing.T) {
	cfg := Config{
		Enabled: true,
		DLQDir:  t.TempDir(),
		Subscriptions: []Subscription{{
			Name:   "sub",
			URL:    "https://hooks.example.com/remilia",
			Secret: "current-secret",
		}},
	}.normalize()
	if cfg.QueueSize != DefaultQueueSize || cfg.Workers != DefaultWorkers || cfg.DropPolicy != DropOldest {
		t.Fatalf("unexpected top-level defaults: %+v", cfg)
	}
	sub := cfg.Subscriptions[0]
	if sub.Timeout != DefaultTimeout || sub.Retry.Max != DefaultRetryMax ||
		sub.Retry.Backoff != DefaultBackoff || sub.Retry.MaxBackoff != DefaultMaxBackoff {
		t.Fatalf("unexpected subscription defaults: %+v", sub)
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
}

func TestConfigValidate(t *testing.T) {
	dir := t.TempDir()
	base := func() Config {
		return Config{
			Enabled:       true,
			DLQDir:        dir,
			Subscriptions: []Subscription{validSubscription("sub")},
		}
	}
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"enabled-no-subscriptions", func(c *Config) { c.Subscriptions = nil }, "at least one subscription"},
		{"enabled-no-dlq", func(c *Config) { c.DLQDir = "" }, "dlq_dir is required"},
		{"bad-drop-policy", func(c *Config) { c.DropPolicy = "drop_random" }, "drop_policy"},
		{"negative-queue", func(c *Config) { c.QueueSize = -1 }, "queue_size"},
		{"zero-workers", func(c *Config) { c.Workers = -1 }, "workers"},
		{"bad-name", func(c *Config) { c.Subscriptions[0].Name = "../escape" }, "invalid name"},
		{"duplicate-name", func(c *Config) {
			c.Subscriptions = append(c.Subscriptions, validSubscription("sub"))
		}, "duplicate subscription"},
		{"missing-secret", func(c *Config) { c.Subscriptions[0].Secret = " " }, "secret is required"},
		{"missing-url", func(c *Config) { c.Subscriptions[0].URL = "" }, "invalid url"},
		{"plain-http-remote", func(c *Config) { c.Subscriptions[0].URL = "http://hooks.example.com/x" }, "loopback"},
		{"bad-scheme", func(c *Config) { c.Subscriptions[0].URL = "ftp://hooks.example.com/x" }, "scheme"},
		{"url-userinfo", func(c *Config) { c.Subscriptions[0].URL = "https://user:pass@hooks.example.com/x" }, "credentials"},
		{"bad-timeout", func(c *Config) { c.Subscriptions[0].Timeout = -time.Second }, "timeout"},
		{"retry-zero", func(c *Config) { c.Subscriptions[0].Retry.Max = -1 }, "retry.max"},
		{"retry-backoff-zero", func(c *Config) { c.Subscriptions[0].Retry.Backoff = -time.Millisecond }, "retry.backoff"},
		{"retry-maxbackoff-small", func(c *Config) { c.Subscriptions[0].Retry.MaxBackoff = time.Nanosecond }, "max_backoff"},
		{"bad-type", func(c *Config) { c.Subscriptions[0].Filters.Types = []Type{"message"} }, "filters.types"},
		{"bad-account", func(c *Config) { c.Subscriptions[0].Filters.Accounts = []string{"t/p"} }, "filters.accounts"},
		{"empty-kind", func(c *Config) { c.Subscriptions[0].Filters.Kinds = []string{" "} }, "filters.kinds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestConfigValidateAcceptsLoopbackHTTP(t *testing.T) {
	for _, raw := range []string{
		"http://localhost:8080/hook",
		"http://127.0.0.1:8080/hook",
		"http://[::1]:8080/hook",
		"https://hooks.example.com/remilia",
	} {
		cfg := Config{
			Enabled:       true,
			DLQDir:        t.TempDir(),
			Subscriptions: []Subscription{validSubscription("sub")},
		}
		cfg.Subscriptions[0].URL = raw
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%s must be accepted: %v", raw, err)
		}
	}
}

func TestConfigSecretRotationAccepted(t *testing.T) {
	cfg := Config{
		Enabled:       true,
		DLQDir:        t.TempDir(),
		Subscriptions: []Subscription{validSubscription("sub")},
	}
	cfg.Subscriptions[0].SecretPrevious = "previous-secret"
	cfg.Subscriptions[0].Filters = Filters{
		Tenants:   []string{"t"},
		Platforms: []string{"p"},
		Accounts:  []string{"t/p/a"},
		Kinds:     []string{"group_message"},
		Types:     []Type{TypeEvent, TypeEffect},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestNewDisabledReturnsNil(t *testing.T) {
	d, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if d != nil {
		t.Fatalf("disabled dispatcher = %+v, want nil", d)
	}
	// nil 安全：调用方可以无条件注入 dispatcher.PublishEvent。
	d.PublishEvent(t.Context(), testEvent("e1"))
	d.PublishEffect(t.Context(), testIdentity(), testEffect())
	if d.Stats() != nil || d.DLQ() != nil {
		t.Fatal("disabled dispatcher must not expose stats/dlq")
	}
	if err := d.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
