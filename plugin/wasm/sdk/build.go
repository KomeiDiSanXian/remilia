package sdk

import "fmt"

// wasm 常量（与 plugin/wasm 的 ABI 对齐）。
const (
	secType     byte = 1
	secImport   byte = 2
	secFunction byte = 3
	secMemory   byte = 5
	secExport   byte = 7
	secCode     byte = 10
	secData     byte = 11

	vtI32 byte = 0x7f
	vtI64 byte = 0x7e

	opCall     byte = 0x10
	opDrop     byte = 0x1a
	opI32Const byte = 0x41
	opI64Const byte = 0x42
	opEnd      byte = 0x0b

	exportMemory = "memory"
	exportAlloc  = "alloc"
	exportHandle = "handle"
)

// BuildModule 把声明式 Module 编码为符合 v2 ABI 的 WASM 模块字节。
//
// 模块布局：
//   - 数据段存放响应 JSON 与各宿主调用请求；
//   - alloc 返回固定请求缓冲区地址（64 KiB）；
//   - handle 按顺序调用声明的宿主函数后返回打包的响应位置。
//
// 同一 Module 每次生成的字节完全一致（确定性编码）。
func BuildModule(mod Module) ([]byte, error) {
	response, err := mod.ResponseJSONBytes()
	if err != nil {
		return nil, err
	}
	if len(response) == 0 {
		return nil, fmt.Errorf("%w: response is empty", ErrInvalidModule)
	}
	if len(mod.HostCalls) > 0 {
		if err := validateHostCalls(mod.HostCalls); err != nil {
			return nil, err
		}
	}
	for i, call := range mod.HostCalls {
		if !isKnownFunction(call.Function) {
			return nil, fmt.Errorf("%w: host call[%d]: unknown function %q", ErrInvalidModule, i, call.Function)
		}
	}

	// 内存布局：响应 → 每个宿主调用的请求/输出缓冲 → alloc 请求缓冲区。
	const responsePtr uint32 = 64
	cursor := alignUp(responsePtr+uint32(len(response)), 8)
	type callLayout struct {
		reqPtr uint32
		reqLen uint32
		outPtr uint32
		outCap uint32
		hasReq bool
	}
	layouts := make([]callLayout, len(mod.HostCalls))
	var dataSegments []dataSegmentSpec
	dataSegments = append(dataSegments, dataSegmentSpec{offset: responsePtr, data: response})
	for i, call := range mod.HostCalls {
		layout := callLayout{}
		switch call.Function {
		case FunctionNow:
			// 无请求/输出缓冲。
		case FunctionLog:
			req := []byte(call.Request)
			layout.reqPtr = cursor
			layout.reqLen = uint32(len(req))
			if len(req) > 0 {
				layout.hasReq = true
			}
			cursor = alignUp(cursor+layout.reqLen, 4)
		default:
			req := []byte(call.Request)
			layout.reqPtr = cursor
			layout.reqLen = uint32(len(req))
			layout.hasReq = true
			cursor = alignUp(cursor+layout.reqLen, 8)
			outCap := call.OutCap
			if outCap == 0 {
				outCap = DefaultOutCap
			}
			layout.outPtr = cursor
			layout.outCap = outCap
			cursor = alignUp(cursor+outCap, 8)
		}
		layouts[i] = layout
		if layout.hasReq {
			dataSegments = append(dataSegments, dataSegmentSpec{
				offset: layout.reqPtr,
				data:   []byte(call.Request),
			})
		}
	}
	requestBase := alignUp(cursor, 64)
	// 至少 4 页；确保静态数据 + 请求缓冲区都在内存内。
	requiredBytes := uint64(requestBase) + uint64(RequestBufferSize)
	requiredPages := max(uint32((requiredBytes+uint64(PageSize)-1)/uint64(PageSize)), 2)
	pages := mod.Pages
	if pages == 0 {
		pages = DefaultMemoryPages
	}
	if pages < requiredPages {
		pages = requiredPages
	}
	if pages > MaxMemoryPages {
		return nil, fmt.Errorf("%w: pages %d exceeds %d", ErrInvalidModule, pages, MaxMemoryPages)
	}
	if uint64(pages)*uint64(PageSize) < requiredBytes {
		return nil, fmt.Errorf("%w: layout requires %d bytes but %d pages provide %d", ErrInvalidModule, requiredBytes, pages, uint64(pages)*uint64(PageSize))
	}

	// 导入表：按首次出现顺序去重。
	var imports []Function
	importIndex := make(map[Function]uint32)
	for _, call := range mod.HostCalls {
		if _, exists := importIndex[call.Function]; exists {
			continue
		}
		importIndex[call.Function] = uint32(len(imports))
		imports = append(imports, call.Function)
	}

	// type section：alloc、handle、host_log、host_now、能力函数。
	types := vec(
		funcType([]byte{vtI32}, []byte{vtI32}),
		funcType([]byte{vtI32, vtI32}, []byte{vtI64}),
		funcType([]byte{vtI32, vtI32, vtI32}, nil),
		funcType(nil, []byte{vtI64}),
		funcType([]byte{vtI32, vtI32, vtI32, vtI32}, []byte{vtI64}),
	)
	var importPayloads [][]byte
	for _, fn := range imports {
		importPayloads = append(importPayloads, importFunc("remilia_host", string(fn), hostCallImportType(fn)))
	}

	// function section：alloc 使用 type 0，handle 使用 type 1。
	functions := vec(u32(0), u32(1))

	// export section：memory、alloc、handle。
	allocIndex := uint32(len(imports))
	handleIndex := allocIndex + 1
	exports := vec(
		exportEntry(exportMemory, 0x02, 0),
		exportEntry(exportAlloc, 0x00, allocIndex),
		exportEntry(exportHandle, 0x00, handleIndex),
	)

	// code section。
	allocCode := append([]byte{opI32Const}, appendSleb32(nil, int32(requestBase))...)
	var handleCode []byte
	for i, call := range mod.HostCalls {
		fnIdx, ok := importIndex[call.Function]
		if !ok {
			return nil, fmt.Errorf("%w: import missing for %s", ErrInvalidModule, call.Function)
		}
		layout := layouts[i]
		switch call.Function {
		case FunctionLog:
			handleCode = append(handleCode, opI32Const)
			handleCode = appendSleb32(handleCode, call.Level)
			handleCode = append(handleCode, opI32Const)
			handleCode = appendSleb32(handleCode, int32(layout.reqPtr))
			handleCode = append(handleCode, opI32Const)
			handleCode = appendSleb32(handleCode, int32(layout.reqLen))
			handleCode = append(handleCode, opCall)
			handleCode = appendU32(handleCode, fnIdx)
		case FunctionNow:
			handleCode = append(handleCode, opCall)
			handleCode = appendU32(handleCode, fnIdx)
			handleCode = append(handleCode, opDrop)
		default:
			handleCode = append(handleCode, opI32Const)
			handleCode = appendSleb32(handleCode, int32(layout.reqPtr))
			handleCode = append(handleCode, opI32Const)
			handleCode = appendSleb32(handleCode, int32(layout.reqLen))
			handleCode = append(handleCode, opI32Const)
			handleCode = appendSleb32(handleCode, int32(layout.outPtr))
			handleCode = append(handleCode, opI32Const)
			handleCode = appendSleb32(handleCode, int32(layout.outCap))
			handleCode = append(handleCode, opCall)
			handleCode = appendU32(handleCode, fnIdx)
			handleCode = append(handleCode, opDrop)
		}
	}
	packed := uint64(responsePtr)<<32 | uint64(len(response))
	handleCode = append(handleCode, opI64Const)
	handleCode = appendSleb64(handleCode, int64(packed))
	bodies := vec(functionBody(nil, allocCode), functionBody(nil, handleCode))

	var segments [][]byte
	for _, seg := range dataSegments {
		segments = append(segments, dataSegment(seg.offset, seg.data))
	}

	sections := [][]byte{
		section(secType, types),
		section(secImport, vec(importPayloads...)),
		section(secFunction, functions),
		section(secMemory, vec(memoryLimits(pages, 0))),
		section(secExport, exports),
		section(secCode, bodies),
		section(secData, vec(segments...)),
	}
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, s := range sections {
		out = append(out, s...)
	}
	return out, nil
}

type dataSegmentSpec struct {
	offset uint32
	data   []byte
}

func alignUp(value, align uint32) uint32 {
	return (value + align - 1) &^ (align - 1)
}

func section(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, u32(uint32(len(payload)))...)
	return append(out, payload...)
}

func vec(items ...[]byte) []byte {
	out := u32(uint32(len(items)))
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

func funcType(params, results []byte) []byte {
	out := []byte{0x60}
	out = append(out, u32(uint32(len(params)))...)
	out = append(out, params...)
	out = append(out, u32(uint32(len(results)))...)
	return append(out, results...)
}

func importFunc(module, name string, typeIndex uint32) []byte {
	out := appendName(nil, module)
	out = appendName(out, name)
	out = append(out, 0x00)
	return append(out, u32(typeIndex)...)
}

func exportEntry(name string, kind byte, index uint32) []byte {
	out := appendName(nil, name)
	out = append(out, kind)
	return append(out, u32(index)...)
}

func memoryLimits(minPages, maxPages uint32) []byte {
	out := []byte{0x00}
	if maxPages != 0 {
		out = []byte{0x01}
	}
	out = append(out, u32(minPages)...)
	if maxPages != 0 {
		out = append(out, u32(maxPages)...)
	}
	return out
}

func functionBody(locals []byte, code []byte) []byte {
	body := u32(uint32(len(locals)))
	body = append(body, locals...)
	body = append(body, code...)
	body = append(body, opEnd)
	return append(u32(uint32(len(body))), body...)
}

func dataSegment(offset uint32, data []byte) []byte {
	out := []byte{0x00, opI32Const}
	out = appendSleb32(out, int32(offset))
	out = append(out, opEnd)
	out = append(out, u32(uint32(len(data)))...)
	return append(out, data...)
}

func appendName(dst []byte, name string) []byte {
	dst = append(dst, u32(uint32(len(name)))...)
	return append(dst, name...)
}

func u32(v uint32) []byte { return appendU32(nil, v) }

func appendU32(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func appendSleb32(dst []byte, v int32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func appendSleb64(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}
