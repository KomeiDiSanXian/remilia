package engine

import (
	"context"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// maxInlineContextCandidates 是单次事件内使用连续 Context 视图数组的上限。
//
// 超过该上限的候选集合使用按需视图（通常上千个普通 matcher 的规则全部失败，
// 预先分配大量 Context 会浪费内存与写屏障）。
const maxInlineContextCandidates = 100

// minArenaContextCandidates 是使用连续 arena 的最小候选数；更小的候选集
// （常见命令路径/规则大多失败）使用按需 scratch 视图以保持 1 次 576B 分配。
const minArenaContextCandidates = 33

// 以下 arena 类型把事件共享数据与 N 个轻量 Context 视图放在同一次堆分配中。
// Context 每个仅 16B（共享数据指针 + matcher 下标），因此常见候选数量只需 1 次分配；
// 每个视图仍是独立对象，handler/规则保留引用后身份不会被其它 matcher 改写。
type contextArena1 struct {
	data  contextData
	slots [1]Context
}

type contextArena2 struct {
	data  contextData
	slots [2]Context
}

type contextArena4 struct {
	data  contextData
	slots [4]Context
}

type contextArena8 struct {
	data  contextData
	slots [8]Context
}

type contextArena16 struct {
	data  contextData
	slots [16]Context
}

type contextArena20 struct {
	data  contextData
	slots [20]Context
}

type contextArena24 struct {
	data  contextData
	slots [24]Context
}

type contextArena32 struct {
	data  contextData
	slots [32]Context
}

type contextArena48 struct {
	data  contextData
	slots [48]Context
}

type contextArena64 struct {
	data  contextData
	slots [64]Context
}

type contextArena80 struct {
	data  contextData
	slots [80]Context
}

type contextArena100 struct {
	data  contextData
	slots [100]Context
}

func initContextData(d *contextData, std context.Context, ev event.Event, emitter effect.Emitter, interactions InteractionService, matchers []*Matcher, primitives clock.Source) {
	d.setContext(std)
	d.ev = ev
	d.emitter = emitter
	d.interactions = interactions
	d.matchers = matchers
	d.primitives = primitives
}

// newInlineContextArena 按候选数量选择最小的连续 arena，返回共享数据与
// 指向同一分配的 n 个 Context 视图；slots 的 data/idx 在分配阶段一次性填好。
func newInlineContextArena(candidates []*Matcher, std context.Context, ev event.Event, emitter effect.Emitter, interactions InteractionService, primitives clock.Source) (*contextData, []Context) {
	n := len(candidates)
	initSlots := func(slots []Context, data *contextData) {
		for i := range candidates {
			slots[i].data = data
			slots[i].idx = i
		}
	}
	switch {
	case n <= 1:
		a := &contextArena1{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 2:
		a := &contextArena2{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 4:
		a := &contextArena4{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 8:
		a := &contextArena8{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 16:
		a := &contextArena16{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 20:
		a := &contextArena20{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 24:
		a := &contextArena24{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 32:
		a := &contextArena32{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 48:
		a := &contextArena48{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 64:
		a := &contextArena64{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	case n <= 80:
		a := &contextArena80{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	default:
		a := &contextArena100{}
		initContextData(&a.data, std, ev, emitter, interactions, candidates, primitives)
		initSlots(a.slots[:n], &a.data)
		return &a.data, a.slots[:n]
	}
}

// newContextBundle 分配事件共享数据与一个 scratch Context 视图（用于按需路径）。
func newContextBundle(std context.Context, ev event.Event, emitter effect.Emitter, interactions InteractionService, primitives clock.Source) (*contextData, *Context) {
	b := &contextBundle{}
	initContextData(&b.data, std, ev, emitter, interactions, nil, primitives)
	b.ctx.data = &b.data
	return &b.data, &b.ctx
}
