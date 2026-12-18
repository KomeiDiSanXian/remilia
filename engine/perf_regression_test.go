package engine

import (
	"context"
	"strconv"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// TestIndexedMatcherSkipsRedundantChecks 固定 #192 的索引快路径契约：
// matchIndexed 只会在候选列表已按索引选中的前提下调用，因此不再重复校验
// kind/命令名/Definition 名称；若被通用 match 检查覆盖，下面两个直接调用
// 会返回 false 并导致测试失败。结构约束（前缀/文本/正则）仍需生效。
func TestIndexedMatcherSkipsRedundantChecks(t *testing.T) {
	e := New()
	def := e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "ping"}).
		ID("indexed/def").
		Handle(parityNoop)
	onCmd := e.OnCommand(event.KindGroupMessage, "ping").
		ID("indexed/on").
		Handle(parityNoop)
	prefixed := e.OnPrefix(event.KindGroupMessage, "!").
		Definition(command.Definition{Name: "ping"}).
		ID("indexed/prefixed").
		Handle(parityNoop)
	e.state.Load().(*engineState).ensureIndex()

	if !def.indexed || !onCmd.indexed || !onCmd.indexedSimple || !prefixed.indexed {
		t.Fatalf("index flags: def=%v on=%v simple=%v prefixed=%v",
			def.indexed, onCmd.indexed, onCmd.indexedSimple, prefixed.indexed)
	}

	cache := acquireMatchCache(parityEvent("/other"))
	defer releaseMatchCache(cache)

	// 索引只会把 ping 候选交给 Definition/OnCommand；matchIndexed 直接接受
	// 已经选中的候选，不再用其它命令名做第二次匹配。
	if inv, ok := def.matchIndexed(cache); !ok || inv == nil || inv.Name != "other" {
		t.Fatalf("indexed definition rechecked command name: inv=%+v ok=%v", inv, ok)
	}
	if _, ok := onCmd.matchIndexed(cache); !ok {
		t.Fatal("indexed OnCommand rechecked command name")
	}
	// 结构约束无法由命令索引表达，仍必须校验（#227）。
	if _, ok := prefixed.matchIndexed(cache); ok {
		t.Fatal("indexed matcher skipped prefix structural constraint")
	}
}

// TestPerEventContextAllocationBudget 固定 #164/#190 的分配预算：
// 稳态命令路径只分配 1 次事件 Context（576B），100 个全命中 matcher 的
// 连续视图也只允许 1 次分配；若退回到每命中一次 Context 拷贝会立即失败。
func TestPerEventContextAllocationBudget(t *testing.T) {
	ctx := WithEmitter(context.Background(), parityNopEmitter{})
	ev := parityEvent("/ping")

	e := New()
	e.OnCommand(event.KindGroupMessage, "ping").ID("perf/ping").Handle(parityNoop)
	if err := e.Process(ctx, ev); err != nil {
		t.Fatalf("warm Process: %v", err)
	}
	var processErr error
	allocs := testing.AllocsPerRun(100, func() {
		processErr = e.Process(ctx, ev)
	})
	if processErr != nil {
		t.Fatalf("Process: %v", processErr)
	}
	if allocs > 1 {
		t.Fatalf("simple command allocations = %.0f, want <= 1", allocs)
	}

	all := New()
	for i := range 100 {
		all.On(event.KindGroupMessage, func(*Context) bool { return true }).
			ID("perf/all/" + strconv.Itoa(i)).
			Handle(parityNoop)
	}
	evAll := parityEvent("hello world")
	if err := all.Process(ctx, evAll); err != nil {
		t.Fatalf("warm all Process: %v", err)
	}
	allocs = testing.AllocsPerRun(50, func() {
		processErr = all.Process(ctx, evAll)
	})
	if processErr != nil {
		t.Fatalf("all Process: %v", processErr)
	}
	if allocs > 1 {
		t.Fatalf("100 matching matchers allocations = %.0f, want <= 1", allocs)
	}
}

// TestRetainedContextsStayIndependentAcrossEvents 用有界保留集合做长循环，
// 验证跨事件看不到 Context 复用/改写，同时共享 ext、身份与解析结果保持稳定。
func TestRetainedContextsStayIndependentAcrossEvents(t *testing.T) {
	e := New()
	const ringCap = 64
	ring := make([]*Context, 0, ringCap)
	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "ping"}).
		ID("retained/ping").
		Handle(func(c *Context) error {
			if _, ok := c.Get("event"); !ok {
				c.Set("event", c.Event().ID)
			}
			if len(ring) == cap(ring) {
				copy(ring, ring[1:])
				ring = ring[:cap(ring)-1]
			}
			ring = append(ring, c)
			return nil
		})

	for i := range 500 {
		ev := parityEvent("/ping arg" + strconv.Itoa(i))
		ev.ID = "retained-" + strconv.Itoa(i)
		if err := e.Process(context.Background(), ev); err != nil {
			t.Fatalf("Process %d: %v", i, err)
		}
	}
	if len(ring) != ringCap {
		t.Fatalf("ring len = %d, want %d", len(ring), ringCap)
	}
	seen := make(map[*Context]struct{}, cap(ring))
	for _, c := range ring {
		if _, dup := seen[c]; dup {
			t.Fatal("retained contexts reused the same pointer")
		}
		seen[c] = struct{}{}
		ev := c.Event()
		if c.HandlerID() != "retained/ping" || c.Command() != "ping" {
			t.Fatalf("identity = %q/%q, want retained/ping/ping", c.HandlerID(), c.Command())
		}
		if len(c.Args()) != 1 || "arg"+ev.ID[len("retained-"):] != c.Args()[0] {
			t.Fatalf("event %q args = %v", ev.ID, c.Args())
		}
		if v, ok := c.Get("event"); !ok || v != ev.ID {
			t.Fatalf("ext = %v/%v, want %q", v, ok, ev.ID)
		}
	}

	// 连续 arena 路径（100 个命中 matcher）保留的视图同样不能跨事件改写。
	all := New()
	total := 0
	var first []*Context
	for i := range 100 {
		all.On(event.KindGroupMessage, func(*Context) bool { return true }).
			ID("arena/" + strconv.Itoa(i)).
			Handle(func(c *Context) error {
				total++
				if len(first) < 100 {
					first = append(first, c)
				}
				return nil
			})
	}
	evA := parityEvent("first-event")
	evA.ID = "arena-first"
	evB := parityEvent("second-event")
	evB.ID = "arena-second"
	if err := all.Process(context.Background(), evA); err != nil {
		t.Fatalf("Process first arena event: %v", err)
	}
	if err := all.Process(context.Background(), evB); err != nil {
		t.Fatalf("Process second arena event: %v", err)
	}
	if total != 200 {
		t.Fatalf("handler calls = %d, want 200", total)
	}
	for i, c := range first {
		if c.Event().ID != "arena-first" || c.HandlerID() != "arena/"+strconv.Itoa(i) {
			t.Fatalf("arena context %d mutated: event=%q id=%q", i, c.Event().ID, c.HandlerID())
		}
	}
}
