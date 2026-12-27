package engine

import (
	"maps"
	"reflect"
	"sync"
)

// Extensions 是类型键扩展存储（#708）。
//
// 键是值的 reflect.Type（通过泛型方法隐式传入）；它和 Context.Get/Set 的
// 字符串键存储完全隔离，二者不会互相覆盖。所有方法并发安全且对 nil 接收者
// 安全；类型不匹配的 GetTyped 返回零值与 false，不 panic。
//
// 存储的是值引用本身：可变值（切片、map、指针、带锁结构体）在 Snapshot 或
// Clone 后仍与原容器共享，需要独立修改时由调用方自行深拷贝或加锁。
type Extensions struct {
	mu sync.RWMutex
	m  map[reflect.Type]any
}

func newExtensions() *Extensions {
	return &Extensions{m: make(map[reflect.Type]any)}
}

func extTypeOf[T any]() reflect.Type {
	return reflect.TypeFor[T]()
}

// Get 按类型键读取原始值。
func (e *Extensions) Get(t reflect.Type) (any, bool) {
	if e == nil || t == nil {
		return nil, false
	}
	e.mu.RLock()
	v, ok := e.m[t]
	e.mu.RUnlock()
	return v, ok
}

// Set 按类型键写入值。
func (e *Extensions) Set(t reflect.Type, v any) {
	if e == nil || t == nil {
		return
	}
	e.mu.Lock()
	if e.m == nil {
		e.m = make(map[reflect.Type]any)
	}
	e.m[t] = v
	e.mu.Unlock()
}

// Delete 删除类型键值；不存在时为空操作。
func (e *Extensions) Delete(t reflect.Type) {
	if e == nil || t == nil {
		return
	}
	e.mu.Lock()
	delete(e.m, t)
	e.mu.Unlock()
}

// GetOrInit 返回类型键值，不存在时调用 init 初始化并原子保存一次。
// init 在写锁内执行，不能回调同一个 Extensions；init 为 nil 时返回 nil。
func (e *Extensions) GetOrInit(t reflect.Type, init func() any) any {
	if e == nil || t == nil {
		return nil
	}
	e.mu.RLock()
	v, ok := e.m[t]
	e.mu.RUnlock()
	if ok {
		return v
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if v, ok := e.m[t]; ok {
		return v
	}
	if init == nil {
		return nil
	}
	nv := init()
	if e.m == nil {
		e.m = make(map[reflect.Type]any)
	}
	e.m[t] = nv
	return nv
}

// Snapshot 返回当前映射的浅拷贝；nil 接收者返回 nil。
func (e *Extensions) Snapshot() map[reflect.Type]any {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make(map[reflect.Type]any, len(e.m))
	maps.Copy(out, e.m)
	return out
}

// Clear 移除所有扩展值。
func (e *Extensions) Clear() {
	if e == nil {
		return
	}
	e.mu.Lock()
	clear(e.m)
	e.mu.Unlock()
}

// Len 返回扩展值数量。
func (e *Extensions) Len() int {
	if e == nil {
		return 0
	}
	e.mu.RLock()
	n := len(e.m)
	e.mu.RUnlock()
	return n
}

func (e *Extensions) clone() *Extensions {
	if e == nil {
		return nil
	}
	out := newExtensions()
	e.mu.RLock()
	maps.Copy(out.m, e.m)
	e.mu.RUnlock()
	return out
}

// GetTyped 读取指定类型的扩展值；不存在或类型不匹配返回零值、false。
func (e *Extensions) GetTyped[T any]() (T, bool) {
	var zero T
	if e == nil {
		return zero, false
	}
	v, ok := e.Get(extTypeOf[T]())
	if !ok {
		return zero, false
	}
	tv, ok := v.(T)
	if !ok {
		return zero, false
	}
	return tv, true
}

// SetTyped 存储指定类型的扩展值。
func (e *Extensions) SetTyped[T any](v T) {
	if e == nil {
		return
	}
	e.Set(extTypeOf[T](), v)
}

// GetOrInitTyped 返回指定类型的扩展值，不存在时调用 init 初始化一次。
func (e *Extensions) GetOrInitTyped[T any](init func() T) T {
	var zero T
	if e == nil || init == nil {
		return zero
	}
	v := e.GetOrInit(extTypeOf[T](), func() any { return init() })
	tv, ok := v.(T)
	if !ok {
		return zero
	}
	return tv
}

// DeleteTyped 删除指定类型的扩展值。
func (e *Extensions) DeleteTyped[T any]() {
	if e == nil {
		return
	}
	e.Delete(extTypeOf[T]())
}
