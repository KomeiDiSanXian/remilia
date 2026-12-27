package nativedev

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type captureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *captureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, cloneEffect(eff))
	e.mu.Unlock()
	return nil
}

func (e *captureEmitter) reset() {
	e.mu.Lock()
	e.effects = nil
	e.mu.Unlock()
}

func (e *captureEmitter) snapshot() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]effect.Effect(nil), e.effects...)
}

func cloneEffect(eff effect.Effect) effect.Effect {
	eff.Message.Segments = append([]event.Segment(nil), eff.Message.Segments...)
	eff.Message.Buttons = append([]effect.Button(nil), eff.Message.Buttons...)
	eff.Message.Embeds = append([]effect.Embed(nil), eff.Message.Embeds...)
	eff.Message.Forward = append([]effect.ForwardNode(nil), eff.Message.Forward...)
	if eff.Message.Stream != nil {
		stream := *eff.Message.Stream
		eff.Message.Stream = &stream
	}
	return eff
}

// RunMain 是生成 Runner 子进程的入口；由临时 main 包调用并传入插件的 Factory。
//
// 协议使用原始标准输出上的单行 JSON；进入函数后立即把 os.Stdout 重定向到
// os.Stderr，避免插件自身的 fmt.Println 等输出破坏控制协议。
func RunMain(factory plugin.Factory, pluginName string) {
	protoOut := os.Stdout
	os.Stdout = os.Stderr
	os.Exit(runRunnerMain(protoOut, factory, pluginName, os.Args[1:]))
}

func runRunnerMain(protoOut io.Writer, factory plugin.Factory, pluginName string, args []string) int {
	fs := flag.NewFlagSet("native-dev-runner", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var configPath, stateDir string
	fs.StringVar(&configPath, "config", "", "validated plugin config JSON path")
	fs.StringVar(&stateDir, "state-dir", "", "persistent dev state directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	writeResponse := func(resp runnerResponse) error {
		data, err := jsonx.Marshal(resp)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(protoOut, string(data))
		return err
	}
	failReady := func(err error) int {
		_ = writeResponse(runnerResponse{Op: "ready", Error: err.Error()})
		return 1
	}
	if factory == nil {
		return failReady(errors.New("nativedev: nil plugin factory"))
	}
	if configPath == "" || stateDir == "" {
		return failReady(errors.New("nativedev: runner requires --config and --state-dir"))
	}
	rawConfig := map[string]any{}
	if data, err := os.ReadFile(configPath); err == nil {
		if len(data) > 0 {
			if err := jsonx.Unmarshal(data, &rawConfig); err != nil {
				return failReady(fmt.Errorf("nativedev: decode config: %w", err))
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return failReady(fmt.Errorf("nativedev: read config: %w", err))
	}

	store, err := filestore.Open(filestore.Config{Dir: stateDir})
	if err != nil {
		return failReady(fmt.Errorf("nativedev: open state store: %w", err))
	}

	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		return failReady(fmt.Errorf("nativedev: register plugin: %w", err))
	}
	manifest, ok := registry.Manifest(pluginName)
	if !ok {
		return failReady(fmt.Errorf("nativedev: plugin.yaml name %q does not match Manifest name", pluginName))
	}
	schema, _ := registry.ConfigSchema(pluginName)
	effectiveConfig := cloneMap(rawConfig)
	if len(schema) > 0 {
		validated, err := plugin.ValidateConfig(schema, rawConfig)
		if err != nil {
			return failReady(fmt.Errorf("nativedev: config for plugin %q: %w", pluginName, err))
		}
		effectiveConfig = validated
	}

	account := identity.AccountRef{Tenant: defaultTenant, Platform: defaultPlatform, Account: defaultAccount}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	startTime, _ := time.Parse(time.RFC3339, DefaultStartTime)
	primitives := clock.Source{
		Clock:       clock.NewVirtual(startTime.UTC()),
		Random:      clock.NewSeededRandom(1),
		IDGenerator: clock.NewSeededIDGenerator(1),
	}
	emitter := &captureEmitter{}
	eng := engine.New()
	eng.SetPrimitives(primitives)
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      manifest.Scope,
		Account:    &account,
		Registry:   registry,
		Engine:     eng,
		State:      store,
		Emitter:    emitter,
		Config:     map[string]map[string]any{pluginName: effectiveConfig},
		Logger:     logger,
		Bus:        plugin.NewBus(),
		Primitives: primitives,
	})
	if err != nil {
		return failReady(fmt.Errorf("nativedev: create host: %w", err))
	}
	runCtx := context.Background()
	if err := host.Start(runCtx); err != nil {
		return failReady(fmt.Errorf("nativedev: start host: %w", err))
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = host.Stop(stopCtx)
	}()
	if err := writeResponse(runnerResponse{
		Op:       "ready",
		Manifest: manifest,
		Schema:   schema,
		Config:   effectiveConfig,
	}); err != nil {
		return 1
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req runnerRequest
		if err := jsonx.Unmarshal(line, &req); err != nil {
			_ = writeResponse(runnerResponse{Op: "result", Error: "nativedev: decode request: " + err.Error()})
			continue
		}
		switch req.Op {
		case "shutdown":
			return 0
		case "event":
			if req.Event == nil {
				_ = writeResponse(runnerResponse{Op: "result", Error: "nativedev: event request has no event"})
				continue
			}
			res := processRunnerEvent(runCtx, eng, host, emitter, store, *req.Event)
			resp := runnerResponse{Op: "result", Result: &res}
			if res.Error != "" {
				resp.Error = res.Error
			}
			if err := writeResponse(resp); err != nil {
				return 1
			}
		default:
			_ = writeResponse(runnerResponse{Op: "result", Error: fmt.Sprintf("nativedev: unknown op %q", req.Op)})
		}
	}
	if err := scanner.Err(); err != nil {
		return 1
	}
	return 0
}

func processRunnerEvent(ctx context.Context, eng *engine.Engine, host *plugin.Host, emitter *captureEmitter, store state.Store, ev event.Event) Result {
	emitter.reset()
	var errs []error
	emitCtx := engine.WithEmitter(ctx, emitter)
	if err := eng.Process(emitCtx, ev); err != nil {
		errs = append(errs, err)
	}
	if err := host.DispatchEvent(ctx, ev, emitter); err != nil {
		errs = append(errs, err)
	}
	res := Result{
		Effects: emitter.snapshot(),
		Audits:  nil,
		State:   snapshotState(ctx, store),
	}
	if err := errors.Join(errs...); err != nil {
		res.Error = err.Error()
	}
	return res
}

func snapshotState(ctx context.Context, store state.Store) []StateEntry {
	entries, err := state.SnapshotAll(ctx, store)
	if err != nil {
		return nil
	}
	out := make([]StateEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, StateEntry{
			Namespace: entry.Namespace,
			Key:       entry.Key,
			Value:     string(entry.Value),
		})
	}
	return out
}
