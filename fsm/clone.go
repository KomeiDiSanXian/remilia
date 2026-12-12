package fsm

import "reflect"

// cloneSession 返回 Session 的深拷贝。
//
// 修复 #196：旧实现只复制 Data 顶层 map，嵌套的 map/slice 仍与缓存共享；
// handler 修改 Get 返回的嵌套值会污染缓存，与从 state.Store 重新解码的语义不一致。
// 这里用反射递归复制 JSON 风格的值，同时保留 map[string]int、[]string 等具体类型。
func cloneSession(s *Session) *Session {
	if s == nil {
		return nil
	}
	out := *s
	if s.Data == nil {
		return &out
	}
	cloner := &valueCloner{seen: make(map[cloneRef]reflect.Value)}
	out.Data = cloner.value(reflect.ValueOf(s.Data)).Interface().(map[string]any)
	return &out
}

// cloneRef 用于在单次克隆中保留指针/切片/映射的别名关系，并避免循环引用导致栈溢出。
type cloneRef struct {
	typ reflect.Type
	ptr uintptr
	len int
	cap int
}

type valueCloner struct {
	seen map[cloneRef]reflect.Value
}

func (c *valueCloner) value(v reflect.Value) reflect.Value {
	if !v.IsValid() {
		return v
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		inner := c.value(v.Elem())
		out := reflect.New(v.Type()).Elem()
		out.Set(inner)
		return out
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		ref := cloneRef{typ: v.Type(), ptr: v.Pointer()}
		if cloned, ok := c.seen[ref]; ok {
			return cloned
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		c.seen[ref] = out
		iter := v.MapRange()
		for iter.Next() {
			out.SetMapIndex(iter.Key(), c.value(iter.Value()))
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		ref := cloneRef{typ: v.Type(), ptr: v.Pointer(), len: v.Len(), cap: v.Cap()}
		if cloned, ok := c.seen[ref]; ok {
			return cloned
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		c.seen[ref] = out
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(c.value(v.Index(i)))
		}
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(c.value(v.Index(i)))
		}
		return out
	case reflect.Pointer:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		ref := cloneRef{typ: v.Type(), ptr: v.Pointer()}
		if cloned, ok := c.seen[ref]; ok {
			return cloned
		}
		out := reflect.New(v.Type().Elem())
		c.seen[ref] = out
		out.Elem().Set(c.value(v.Elem()))
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		// 先整体浅拷贝，保留未导出字段（例如 time.Time 的 wall/ext/loc）。
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath != "" || !out.Field(i).CanSet() {
				continue
			}
			out.Field(i).Set(c.value(v.Field(i)))
		}
		return out
	default:
		// 标量、函数、channel 等按原值返回；JSON 风格会话数据不包含可变引用。
		return v
	}
}
