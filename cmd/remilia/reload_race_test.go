package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
)

func (r *loggingRecorder) snapshot() []LoggingConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]LoggingConfig(nil), r.applied...)
}

// TestConfigReloaderConcurrentReloadSameContentAppliesOnce 验证多个 goroutine
// 同时提交相同内容时，apply 只发生一次且全部返回 nil；可抓住把去重检查移到
// applyMu 之外或移除串行化导致的重复应用/数据竞争。
func TestConfigReloaderConcurrentReloadSameContentAppliesOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile initial: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)
	defer r.Close()

	raw := reloadConfigBody("debug", "json")
	const workers = 16
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			errs <- r.Reload(raw)
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Reload returned error: %v", err)
		}
	}
	if got := rec.count(); got != 1 {
		t.Fatalf("apply count = %d, want 1", got)
	}
	if got := rec.last(); got.Level != "debug" || got.Format != "json" {
		t.Fatalf("applied logging = %+v, want debug/json", got)
	}
	if status := r.Health(); status.Error != "" {
		t.Fatalf("health error = %q, want empty", status.Error)
	}
}

// TestConfigReloaderConcurrentReloadDistinctContentsSerializes 验证并发提交
// 不同合法配置时每次都被接受一次、健康检查保持一致且无数据竞争；可抓住
// applyMu 缺失、lastApplied/current 无锁更新或 Health 与 Reload 的竞态。
func TestConfigReloaderConcurrentReloadDistinctContentsSerializes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	initial := reloadConfigBody("info", "text")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatalf("WriteFile initial: %v", err)
	}
	rec := &loggingRecorder{}
	r := newTestReloader(t, path, parseBody(t, initial), rec, 0)
	defer r.Close()

	cases := []struct {
		level  string
		format string
	}{
		{"debug", "text"},
		{"debug", "json"},
		{"info", "json"},
		{"warn", "text"},
		{"warn", "json"},
		{"error", "text"},
		{"error", "json"},
	}
	type input struct {
		raw []byte
		lg  LoggingConfig
	}
	inputs := make([]input, 0, len(cases))
	for _, tc := range cases {
		inputs = append(inputs, input{
			raw: reloadConfigBody(tc.level, tc.format),
			lg:  LoggingConfig{Level: tc.level, Format: tc.format},
		})
	}

	start := make(chan struct{})
	errs := make(chan error, len(inputs))
	var wg sync.WaitGroup
	var healthError atomic.Bool
	for _, in := range inputs {
		wg.Add(1)
		go func(in input) {
			defer wg.Done()
			<-start
			err := r.Reload(in.raw)
			if err != nil {
				errs <- err
				return
			}
			if status := r.Health(); status.Error != "" {
				healthError.Store(true)
			}
			errs <- nil
		}(in)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Reload returned error: %v", err)
		}
	}
	if healthError.Load() {
		t.Fatal("Health reported an error after valid concurrent reloads")
	}
	if got := rec.count(); got != len(inputs) {
		t.Fatalf("apply count = %d, want %d", got, len(inputs))
	}
	counts := make(map[LoggingConfig]int, len(inputs))
	for _, applied := range rec.snapshot() {
		counts[applied]++
	}
	for _, in := range inputs {
		if counts[in.lg] != 1 {
			t.Fatalf("applied config %+v count = %d, want 1 (all=%v)", in.lg, counts[in.lg], counts)
		}
	}
	status := r.Health()
	if status.Error != "" || status.LastSuccess.IsZero() || len(status.RestartRequired) != 0 {
		t.Fatalf("unexpected health after concurrent reloads: %+v", status)
	}
}

// configFileStore 是带读取信号的并发安全内存配置源。
type configFileStore struct {
	mu        sync.Mutex
	content   []byte
	third     []byte
	thirdSeen chan struct{}
	thirdOnce sync.Once
}

func (s *configFileStore) set(content []byte) {
	s.mu.Lock()
	s.content = append([]byte(nil), content...)
	s.mu.Unlock()
}

func (s *configFileStore) read(string) ([]byte, error) {
	s.mu.Lock()
	data := append([]byte(nil), s.content...)
	isThird := len(s.third) > 0 && bytes.Equal(data, s.third)
	s.mu.Unlock()
	if isThird {
		s.thirdOnce.Do(func() { close(s.thirdSeen) })
	}
	return data, nil
}

// TestConfigReloaderWatcherAndReloadNowSerializeConcurrentApply 验证 watcher
// 轮询与手动 ReloadNow 并发时的串行化：watcher 在 apply 内被阻塞期间，
// ReloadNow 读取新文件也不能并发进入 apply；最终只应用两次且配置顺序正确。
// 可抓住 applyMu 缺失/顺序错误/Health 与 watcher 之间的竞态。
func TestConfigReloaderWatcherAndReloadNowSerializeConcurrentApply(t *testing.T) {
	// #729：watcher 与手动 ReloadNow 的串行化在 synctest 气泡内验证，使用虚拟时钟与内存配置源。
	synctest.Test(t, func(t *testing.T) {
		initial := reloadConfigBody("info", "text")
		next := reloadConfigBody("debug", "text")
		third := reloadConfigBody("warn", "json")
		store := &configFileStore{
			content:   initial,
			third:     third,
			thirdSeen: make(chan struct{}),
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }

		var active, maxActive atomic.Int32
		var calls atomic.Int32
		var appliedMu sync.Mutex
		var applied []LoggingConfig
		appliedCh := make(chan LoggingConfig, 8)
		apply := func(cfg *Config) error {
			cur := active.Add(1)
			for {
				max := maxActive.Load()
				if cur <= max || maxActive.CompareAndSwap(max, cur) {
					break
				}
			}
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			appliedMu.Lock()
			applied = append(applied, cfg.Logging)
			appliedMu.Unlock()
			appliedCh <- cfg.Logging
			active.Add(-1)
			return nil
		}
		appliedSnapshot := func() []LoggingConfig {
			appliedMu.Lock()
			defer appliedMu.Unlock()
			return append([]LoggingConfig(nil), applied...)
		}

		r, err := newConfigReloader(reloadOptions{
			Enabled:  true,
			Path:     "config.yaml",
			Interval: time.Millisecond,
			Debounce: 0,
			Logger:   discardLogger(),
			Initial:  parseBody(t, initial),
			Apply:    apply,
			ReadFile: store.read,
		})
		if err != nil {
			t.Fatalf("newConfigReloader: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(func() {
			releaseFirst()
			cancel()
			r.Close()
		})
		r.Start(ctx)

		store.set(next)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("watcher did not apply changed config; health=%+v", r.Health())
		}
		if got := appliedSnapshot(); len(got) != 0 {
			t.Fatalf("apply recorded %d configs before first apply released: %v", len(got), got)
		}

		store.set(third)
		type reloadNowOutcome struct {
			result control.ConfigReloadResult
			err    error
		}
		reloadNowCh := make(chan reloadNowOutcome, 1)
		go func() {
			result, err := r.ReloadNow(context.Background())
			reloadNowCh <- reloadNowOutcome{result: result, err: err}
		}()
		select {
		case <-store.thirdSeen:
		case <-time.After(5 * time.Second):
			t.Fatal("ReloadNow did not read the updated third config")
		}
		releaseFirst()

		var outcome reloadNowOutcome
		select {
		case outcome = <-reloadNowCh:
		case <-time.After(5 * time.Second):
			t.Fatal("ReloadNow did not return")
		}
		if outcome.err != nil {
			t.Fatalf("ReloadNow: %v", outcome.err)
		}
		if !outcome.result.Applied || outcome.result.Status.Error != "" {
			t.Fatalf("ReloadNow result = %+v, want applied without error", outcome.result)
		}
		if got := maxActive.Load(); got != 1 {
			t.Fatalf("apply max concurrency = %d, want 1", got)
		}
		var sequence []LoggingConfig
		for len(sequence) < 2 {
			select {
			case lg := <-appliedCh:
				sequence = append(sequence, lg)
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for applied configs, got %v", sequence)
			}
		}
		if sequence[0].Level != "debug" || sequence[0].Format != "text" {
			t.Fatalf("first applied = %+v, want debug/text", sequence[0])
		}
		if sequence[1].Level != "warn" || sequence[1].Format != "json" {
			t.Fatalf("second applied = %+v, want warn/json", sequence[1])
		}
		if status := r.Health(); status.Error != "" || len(status.RestartRequired) != 0 {
			t.Fatalf("unexpected health: %+v", status)
		}

		cancel()
		r.Close()
		if got := len(appliedSnapshot()); got != 2 {
			t.Fatalf("applied count = %d, want 2", got)
		}
	})
}

// firstChangeReader 首次读取返回初始内容（供 seed 使用），之后返回新内容并在
// 第一次返回新内容时关闭 changed，作为 watcher 进入 settles/debounce 的信号。
type firstChangeReader struct {
	mu      sync.Mutex
	initial []byte
	next    []byte
	reads   int
	changed chan struct{}
	once    sync.Once
}

func (r *firstChangeReader) read(string) ([]byte, error) {
	r.mu.Lock()
	r.reads++
	changed := r.reads > 1
	value := r.initial
	if changed {
		value = r.next
	}
	r.mu.Unlock()
	out := append([]byte(nil), value...)
	if changed {
		r.once.Do(func() { close(r.changed) })
	}
	return out, nil
}

// TestConfigReloaderCloseCancelsWatcherDuringDebounce 验证 watcher 在等待防抖
// 窗口时收到 context 取消可以立即退出且不会应用尚未稳定的配置；若 settle
// 忽略 ctx.Done，Close 会被长防抖阻塞并被测试超时捕获。
func TestConfigReloaderCloseCancelsWatcherDuringDebounce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		initial := reloadConfigBody("info", "text")
		next := reloadConfigBody("debug", "json")
		reader := &firstChangeReader{
			initial: initial,
			next:    next,
			changed: make(chan struct{}),
		}
		rec := &loggingRecorder{}
		r, err := newConfigReloader(reloadOptions{
			Enabled:  true,
			Path:     "config.yaml",
			Interval: time.Millisecond,
			Debounce: time.Hour,
			Logger:   discardLogger(),
			Initial:  parseBody(t, initial),
			Apply:    rec.apply,
			ReadFile: reader.read,
		})
		if err != nil {
			t.Fatalf("newConfigReloader: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(func() {
			cancel()
			r.Close()
		})
		r.Start(ctx)

		select {
		case <-reader.changed:
		case <-time.After(5 * time.Second):
			t.Fatalf("watcher did not read changed config; health=%+v", r.Health())
		}
		cancel()
		done := make(chan struct{})
		go func() {
			r.Close()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not cancel watcher debounce")
		}
		if got := rec.count(); got != 0 {
			t.Fatalf("debounced config applied %d times, want 0", got)
		}
		if status := r.Health(); status.Error != "" {
			t.Fatalf("health error = %q, want empty", status.Error)
		}
	})
}
