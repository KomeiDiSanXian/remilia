package wasm

import (
	"os"
	"path/filepath"
	"testing"
)

// fixtureOptions 描述一个手工拼装的 WASM 模块。
//
// 测试不依赖 TinyGo/wat2wasm：所有 section 都用最小 LEB128 编码直接写入，
// 这样 CI 只需要 Go 工具链就能覆盖真实编译/实例化路径。
type fixtureOptions struct {
	response string
	logText  string
	// firstError 非空时，handle 第一次返回该错误 JSON，之后返回 response。
	// guest 内存 7000 处用 1 字节记录“已经失败过”。
	firstError string
	// hostCalls 按顺序在 handle 内调用能力宿主函数，并把返回值 i64 写到
	// StatusPtr 供测试读取（#424）。
	hostCalls    []hostCallSpec
	pages        uint32
	maxPages     uint32
	allocPtr     uint32
	respPtr      uint32
	logPtr       uint32
	omitMemory   bool
	omitAlloc    bool
	omitHandle   bool
	badHandleSig bool
	// badRespPtr 让 handle 返回越界指针，用于验证内存边界检查。
	badRespPtr bool
	// badLogPtr 让 host_log 传入越界地址，用于验证宿主函数内存边界检查。
	badLogPtr  bool
	trap       bool
	loop       bool
	importWASI bool
	// noHostImports 生成不导入任何宿主函数的模块。
	noHostImports bool
	// logRequest 为 true 时把 handle 收到的请求 JSON 作为日志输出，用于断言
	// event/command/timer/proactive 请求内容。
	logRequest bool
	// hostCallsOnce 为 true 时仅在第一次 handle 调用执行 hostCalls（用内存标志
	// 记录），用于定时器触发回调不重复注册定时器。
	hostCallsOnce bool
}

// hostCallSpec 描述一次宿主能力函数调用。ResponseLimit 为 0 时使用默认 outCap。
type hostCallSpec struct {
	Function string
	Request  string
	OutCap   uint32
}

// hostCallLayout 是 fixture 中宿主调用缓冲区/状态地址的确定性布局。
type hostCallLayout struct {
	ReqPtr    uint32
	ReqLen    uint32
	OutPtr    uint32
	OutCap    uint32
	StatusPtr uint32
}

const hostCallStride uint32 = 8192

func hostCallLayouts(calls []hostCallSpec) []hostCallLayout {
	out := make([]hostCallLayout, len(calls))
	for i, call := range calls {
		base := uint32(8192) + uint32(i)*hostCallStride
		cap := call.OutCap
		if cap == 0 {
			cap = 4096
		}
		out[i] = hostCallLayout{
			ReqPtr:    base,
			ReqLen:    uint32(len(call.Request)),
			OutPtr:    base + 2048,
			OutCap:    cap,
			StatusPtr: base + 6144,
		}
	}
	return out
}

func writeHostCallFixture(t testing.TB, opts fixtureOptions, calls ...hostCallSpec) (string, []hostCallLayout) {
	t.Helper()
	opts.hostCalls = append([]hostCallSpec(nil), calls...)
	return writeFixture(t, opts), hostCallLayouts(calls)
}

func writeFixture(t testing.TB, opts fixtureOptions) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plugin.wasm")
	if err := os.WriteFile(path, buildModule(t, opts), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func buildModule(t testing.TB, opts fixtureOptions) []byte {
	t.Helper()
	if opts.pages == 0 {
		opts.pages = 1
	}
	if opts.allocPtr == 0 {
		opts.allocPtr = 2048
	}
	if opts.respPtr == 0 {
		opts.respPtr = 4096
	}
	if opts.logPtr == 0 {
		opts.logPtr = 6000
	}
	if opts.logText == "" {
		opts.logText = "hello from wasm"
	}
	if opts.response == "" {
		opts.response = `{"schema":1,"effects":[{"action":"send","message":{"segments":[{"type":"text","text":"pong"}]}}]}`
	}
	if len(opts.hostCalls) > 0 && opts.pages < 2 {
		opts.pages = 2
	}
	layouts := hostCallLayouts(opts.hostCalls)

	// type section: alloc、handle、host_log、host_now、能力宿主函数。
	types := vec(
		funcType([]byte{vtI32}, []byte{vtI32}),
		funcType([]byte{vtI32, vtI32}, []byte{vtI64}),
		funcType([]byte{vtI32, vtI32, vtI32}, nil),
		funcType(nil, []byte{vtI64}),
		funcType([]byte{vtI32, vtI32, vtI32, vtI32}, []byte{vtI64}),
	)

	// import section: remilia_host.host_log / host_now（可选 wasi 导入用于拒绝测试）。
	var imports [][]byte
	importIndex := make(map[string]uint32)
	addImport := func(module, name string, typeIndex uint32) {
		if _, exists := importIndex[module+"."+name]; exists {
			return
		}
		importIndex[module+"."+name] = uint32(len(imports))
		imports = append(imports, importFunc(module, name, typeIndex))
	}
	if !opts.noHostImports {
		addImport("remilia_host", HostLog, 2)
		addImport("remilia_host", HostNow, 3)
	}
	for _, call := range opts.hostCalls {
		addImport("remilia_host", call.Function, 4)
	}
	if opts.importWASI {
		addImport("wasi_snapshot_preview1", "fd_write", 2)
	}

	// function section: 已导入函数之后的 type index。
	var functions [][]byte
	if !opts.omitAlloc {
		functions = append(functions, u32(0))
	}
	if !opts.omitHandle {
		if opts.badHandleSig {
			functions = append(functions, u32(0)) // (i32)->i32，签名不符合 ABI
		} else {
			functions = append(functions, u32(1))
		}
	}

	// export section: 函数索引 = imports + 本地函数顺序。
	var exports [][]byte
	if !opts.omitMemory {
		exports = append(exports, exportEntry(ExportMemory, 0x02, 0))
	}
	base := uint32(len(imports))
	if !opts.omitAlloc {
		exports = append(exports, exportEntry(ExportAlloc, 0x00, base))
		base++
	}
	if !opts.omitHandle {
		exports = append(exports, exportEntry(ExportHandle, 0x00, base))
	}

	// code section：alloc 返回固定地址；handle 调用宿主函数后返回打包指针。
	var bodies [][]byte
	if !opts.omitAlloc {
		bodies = append(bodies, functionBody(nil,
			append([]byte{opI32Const}, appendSleb32(nil, int32(opts.allocPtr))...),
		))
	}
	if !opts.omitHandle {
		var code []byte
		if opts.badHandleSig {
			code = append(code, opI32Const, 0x00)
		} else if opts.trap {
			code = append(code, opUnreachable)
		} else if opts.loop {
			// loop br 0 end + i64.const 0：死循环，用于验证调用超时。
			// 循环后的常量不可达，但满足函数返回 i64 的类型校验。
			code = append(code, opLoop, 0x40, opBr, 0x00, opEnd, opI64Const, 0x00)
		} else {
			if !opts.noHostImports {
				code = append(code,
					opCall, 0x01, // host_now
					opDrop,
				)
				if opts.logRequest {
					code = append(code,
						opI32Const, 0x01, // info
						opLocalGet, 0x00,
						opLocalGet, 0x01,
						opCall, 0x00, // host_log(level, requestPtr, requestLen)
					)
				} else {
					code = append(code,
						opI32Const,
					)
					code = appendSleb32(code, 3) // error 级别
					logPtr := opts.logPtr
					if opts.badLogPtr {
						logPtr = 65530
					}
					code = append(code, opI32Const)
					code = appendSleb32(code, int32(logPtr))
					code = append(code, opI32Const)
					code = appendSleb32(code, int32(len(opts.logText)))
					code = append(code, opCall, 0x00) // host_log
				}
			}
			if len(opts.hostCalls) > 0 {
				if opts.hostCallsOnce {
					// if flag == 0 { flag = 1; hostCalls... }
					code = append(code,
						opI32Const,
					)
					code = appendSleb32(code, int32(hostCallsFlagPtr))
					code = append(code, opI32Load8U, 0x00, 0x00, opI32Eqz, opIf, 0x40)
					code = append(code, opI32Const)
					code = appendSleb32(code, int32(hostCallsFlagPtr))
					code = append(code, opI32Const, 0x01, opI32Store8, 0x00, 0x00)
				}
				for i, call := range opts.hostCalls {
					layout := layouts[i]
					funcIdx, ok := importIndex["remilia_host."+call.Function]
					if !ok {
						t.Fatalf("fixture: host call %q was not imported", call.Function)
					}
					code = append(code,
						opI32Const,
					)
					code = appendSleb32(code, int32(layout.StatusPtr))
					code = append(code, opI32Const)
					code = appendSleb32(code, int32(layout.ReqPtr))
					code = append(code, opI32Const)
					code = appendSleb32(code, int32(layout.ReqLen))
					code = append(code, opI32Const)
					code = appendSleb32(code, int32(layout.OutPtr))
					code = append(code, opI32Const)
					code = appendSleb32(code, int32(layout.OutCap))
					code = append(code, opCall)
					code = appendU32(code, funcIdx)
					code = append(code, opI64Store, 0x03, 0x00)
				}
				if opts.hostCallsOnce {
					code = append(code, opEnd)
				}
			}
			okPacked := uint64(opts.respPtr)<<32 | uint64(len(opts.response))
			if opts.firstError != "" {
				// 第一次调用返回 error 响应并写入标记；后续返回正常响应。
				errorPacked := uint64(errorPtr)<<32 | uint64(len(opts.firstError))
				code = append(code,
					opI32Const,
				)
				code = appendSleb32(code, int32(counterPtr))
				code = append(code, opI32Load8U, 0x00, 0x00, opI32Eqz, opIf, 0x7e, opI32Const)
				code = appendSleb32(code, int32(counterPtr))
				code = append(code, opI32Const, 0x01, opI32Store8, 0x00, 0x00, opI64Const)
				code = appendSleb64(code, int64(errorPacked))
				code = append(code, opElse, opI64Const)
				code = appendSleb64(code, int64(okPacked))
				code = append(code, opEnd)
			} else {
				code = append(code, opI64Const)
				respPtr := opts.respPtr
				if opts.badRespPtr {
					respPtr = 65530
				}
				packed := uint64(respPtr)<<32 | uint64(len(opts.response))
				code = appendSleb64(code, int64(packed))
			}
		}
		bodies = append(bodies, functionBody(nil, code))
	}

	sections := [][]byte{
		section(secType, types),
		section(secImport, vec(imports...)),
		section(secFunction, vec(functions...)),
		section(secMemory, vec(memoryLimits(opts.pages, opts.maxPages))),
		section(secExport, vec(exports...)),
		section(secCode, vec(bodies...)),
	}
	// 数据处理段：响应 JSON 与日志文本放在固定偏移，便于 handle 直接返回。
	if !opts.trap && !opts.loop && !opts.importWASI {
		segments := [][]byte{
			dataSegment(opts.respPtr, []byte(opts.response)),
			dataSegment(opts.logPtr, []byte(opts.logText)),
		}
		if opts.firstError != "" {
			segments = append(segments, dataSegment(errorPtr, []byte(opts.firstError)))
		}
		for i, call := range opts.hostCalls {
			if call.Request != "" {
				segments = append(segments, dataSegment(layouts[i].ReqPtr, []byte(call.Request)))
			}
		}
		sections = append(sections, section(secData, vec(segments...)))
	}

	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, s := range sections {
		out = append(out, s...)
	}
	return out
}

// WASM 常量。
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

	opUnreachable byte = 0x00
	opCall        byte = 0x10
	opDrop        byte = 0x1a
	opI32Const    byte = 0x41
	opI64Const    byte = 0x42
	opLoop        byte = 0x03
	opBr          byte = 0x0c
	opEnd         byte = 0x0b
	opLocalGet    byte = 0x20
	opI32Load8U   byte = 0x2d
	opI64Store    byte = 0x37
	opI32Store8   byte = 0x3a
	opI32Eqz      byte = 0x45
	opIf          byte = 0x04
	opElse        byte = 0x05

	// errorPtr/counterPtr 是 once-error fixture 使用的固定内存位置。
	errorPtr   uint32 = 5000
	counterPtr uint32 = 7000
	// hostCallsFlagPtr 是 hostCallsOnce 使用的标志字节。
	hostCallsFlagPtr uint32 = 7100
)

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

// appendU32 写入无符号 LEB128。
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

// appendSleb32 写入有符号 LEB128（i32）。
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

// appendSleb64 写入有符号 LEB128（i64）。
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
