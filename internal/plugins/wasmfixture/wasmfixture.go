// Package wasmfixture builds tiny valid core-WASM guests by hand so every
// test package that needs a real plugin runtime shares one fixture owner and
// no external WASM toolchain. Every host import shares the ABI v1
// (i32, i32) -> i32 shape; the guest exports the three lifecycle functions
// plus its memory. Data chunks land at fixed guest offsets the test bodies
// reference, and guest buffers live at GuestBufferOffset, far above any
// fixture payload. Shape variants omit one lifecycle export, declare one
// void, or add a result-bearing _initialize for the host's pre-flight and
// initializer regressions.
package wasmfixture

// GuestBufferOffset is the scratch region guests use for host-call buffers,
// far above any fixture data segment.
const GuestBufferOffset = 4096

var response = []byte(`{"panels":[{"id":"fixture","title":"Fixture panel","data":{"status":"ok"}}]}`)

// Response is the base fixture's published panel document.
func Response() []byte { return append([]byte(nil), response...) }

// DataChunk is one data segment landed at a fixed guest offset.
type DataChunk struct {
	Offset int
	Bytes  []byte
}

// Module is the base guest: it imports only mv_write_output and publishes
// Response on every mv_handle call.
func Module() []byte {
	return ModuleWith([]string{"mv_write_output"},
		HandleBody(CallImport(0, 0, len(response))),
		[]DataChunk{{0, response}})
}

// ModuleWith assembles one guest around the given host imports, a custom
// mv_handle body and data segments, with a no-op mv_shutdown. Import indices
// follow the slice order, so CallImport(n, ...) addresses imports[n].
func ModuleWith(imports []string, handle []byte, chunks []DataChunk) []byte {
	return ModuleWithShutdown(imports, handle, nil, chunks)
}

// ModuleWithShutdown is ModuleWith with an explicit mv_shutdown body; nil
// keeps the no-op lifecycle body. A shutdown body lets a test observe that
// runtime.Close really invoked the guest's mv_shutdown (for example by
// emitting a metric through a gated host import).
func ModuleWithShutdown(imports []string, handle, shutdown []byte, chunks []DataChunk) []byte {
	return ModuleWithLifecycle(imports, Lifecycle{Handle: handle, Shutdown: shutdown}, chunks)
}

// Lifecycle holds the guest's three lifecycle bodies. A nil body keeps the
// default no-op that returns zero, so existing fixtures name only the body
// under test.
type Lifecycle struct {
	Init     []byte
	Handle   []byte
	Shutdown []byte
}

// ReturnBody is a lifecycle body that returns v without any host call. The
// ABI reads a nonzero return from every lifecycle export as a guest failure,
// so tests use this to prove the host honors it.
func ReturnBody(v int) []byte {
	return append(append([]byte{0x00}, I32Const(v)...), 0x0b)
}

// ModuleWithLifecycle assembles one guest around the given imports, explicit
// lifecycle bodies and data segments. Import indices follow the slice order,
// so CallImport(n, ...) addresses imports[n].
func ModuleWithLifecycle(imports []string, lifecycle Lifecycle, chunks []DataChunk) []byte {
	return buildModule(imports, lifecycle, chunks, moduleShape{})
}

// ModuleMissingExport assembles the base guest without one lifecycle export,
// keeping the function body in place. It is the shape the host's compile and
// export pre-flight must refuse without any guest code running.
func ModuleMissingExport(export string) []byte {
	return buildModule([]string{"mv_write_output"},
		Lifecycle{Handle: HandleBody(CallImport(0, 0, len(response)))},
		[]DataChunk{{0, response}}, moduleShape{omitExport: export})
}

// ModuleVoidExport assembles the base guest with one lifecycle export
// declared () -> () instead of the ABI's () -> i32, its body the void no-op
// (the other slots keep the zero-return no-op). The host must refuse the
// shape at the shared compile pre-flight, before any guest code runs.
func ModuleVoidExport(export string) []byte {
	return buildModule([]string{"mv_write_output"}, Lifecycle{},
		[]DataChunk{{0, response}}, moduleShape{voidExport: export})
}

// ModuleWithInitializer assembles the base guest plus a result-bearing
// _initialize export running the given body, the older reactor initializer
// the host calls before mv_init. A nonzero return must fail the load.
func ModuleWithInitializer(initializer []byte) []byte {
	return buildModule([]string{"mv_write_output"},
		Lifecycle{Handle: HandleBody(CallImport(0, 0, len(response)))},
		[]DataChunk{{0, response}}, moduleShape{initializer: initializer})
}

// ModuleWithStart assembles the base guest plus a start section (id 8) running
// the given () -> () body at instantiation, before any lifecycle export. The
// start function is not exported; wazero executes it inside InstantiateModule,
// so a looping body proves the load deadline bounds instantiation (M4).
func ModuleWithStart(start []byte) []byte {
	return buildModule([]string{"mv_write_output"},
		Lifecycle{Handle: HandleBody(CallImport(0, 0, len(response)))},
		[]DataChunk{{0, response}}, moduleShape{start: start})
}

// LoopStartBody spins forever as a () -> () start function: no locals, loop
// void, br 0, end loop, end function. Only the load deadline terminates it,
// because the start section runs inside InstantiateModule.
func LoopStartBody() []byte {
	return []byte{0x00, 0x03, 0x40, 0x0c, 0x00, 0x0b, 0x0b}
}

// ModuleWithTable assembles the base guest plus one funcref table declaring the
// given minimum and, when hasMax, maximum. A huge minimum proves the host caps
// declared table sizes before instantiation allocates the references (M5).
func ModuleWithTable(min, max uint32, hasMax bool) []byte {
	return buildModule([]string{"mv_write_output"},
		Lifecycle{Handle: HandleBody(CallImport(0, 0, len(response)))},
		[]DataChunk{{0, response}}, moduleShape{table: &tableSpec{min: min, max: max, hasMax: hasMax}})
}

// tableSpec is one declared funcref table's limits.
type tableSpec struct {
	min    uint32
	max    uint32
	hasMax bool
}

// ModuleWithoutMemory assembles one guest with no memory section and no
// memory export around the given imports and mv_handle body. Every host
// import that carries data must deny such a guest instead of touching its
// absent memory, so the tests for that refusal build their module here. No
// data segment is possible: a guest without memory cannot hold one.
func ModuleWithoutMemory(imports []string, handle []byte) []byte {
	return buildModule(imports, Lifecycle{Handle: handle}, nil, moduleShape{noMemory: true})
}

// moduleShape carries the optional shape mutations a test needs beyond the
// base guest: one omitted lifecycle export, one lifecycle export declared
// () -> () instead of () -> i32, an optional result-bearing _initialize, an
// optional start-section body, an optional declared table, and no memory
// section or memory export at all.
type moduleShape struct {
	omitExport  string
	voidExport  string
	initializer []byte
	start       []byte
	table       *tableSpec
	noMemory    bool
}

func buildModule(imports []string, lifecycle Lifecycle, chunks []DataChunk, shape moduleShape) []byte {
	module := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}

	writeFunc := append([]byte{0x60}, vec([][]byte{{0x7f}, {0x7f}})...)
	writeFunc = append(writeFunc, vec([][]byte{{0x7f}})...)
	lifecycleFunc := append([]byte{0x60}, vec(nil)...)
	lifecycleFunc = append(lifecycleFunc, vec([][]byte{{0x7f}})...)
	types := [][]byte{writeFunc, lifecycleFunc}
	voidTypeIdx := -1
	if shape.voidExport != "" {
		voidFunc := append([]byte{0x60}, vec(nil)...)
		voidFunc = append(voidFunc, vec(nil)...)
		types = append(types, voidFunc)
		voidTypeIdx = len(types) - 1
	}
	if shape.start != nil && voidTypeIdx < 0 {
		voidFunc := append([]byte{0x60}, vec(nil)...)
		voidFunc = append(voidFunc, vec(nil)...)
		types = append(types, voidFunc)
		voidTypeIdx = len(types) - 1
	}
	module = append(module, section(1, vec(types))...)

	var impEntries [][]byte
	for _, name := range imports {
		imp := append(nameBytes("env"), nameBytes(name)...)
		imp = append(imp, 0x00, 0x00)
		impEntries = append(impEntries, imp)
	}
	module = append(module, section(2, vec(impEntries))...)

	slots := []struct {
		name  string
		index int
	}{
		{"mv_init", 0},
		{"mv_handle", 1},
		{"mv_shutdown", 2},
	}
	funcTypes := [][]byte{{0x01}, {0x01}, {0x01}}
	for i, slot := range slots {
		if slot.name == shape.voidExport {
			funcTypes[i] = []byte{0x02}
		}
	}
	if shape.initializer != nil {
		funcTypes = append(funcTypes, []byte{0x01})
	}
	if shape.start != nil {
		funcTypes = append(funcTypes, []byte{byte(voidTypeIdx)})
	}
	module = append(module, section(3, vec(funcTypes))...)
	if shape.table != nil {
		entry := []byte{0x70} // funcref
		if shape.table.hasMax {
			entry = append(entry, 0x01)
			entry = append(entry, uleb(uint64(shape.table.min))...)
			entry = append(entry, uleb(uint64(shape.table.max))...)
		} else {
			entry = append(entry, 0x00)
			entry = append(entry, uleb(uint64(shape.table.min))...)
		}
		module = append(module, section(4, vec([][]byte{entry}))...)
	}
	if !shape.noMemory {
		module = append(module, section(5, vec([][]byte{{0x00, 0x01}}))...)
	}

	n := len(imports)
	var exports [][]byte
	for _, spec := range slots {
		if spec.name == shape.omitExport {
			continue
		}
		exports = append(exports, exportBytes(spec.name, 0, byte(n+spec.index)))
	}
	if !shape.noMemory {
		exports = append(exports, exportBytes("memory", 2, 0))
	}
	if shape.initializer != nil {
		exports = append(exports, exportBytes("_initialize", 0, byte(n+3)))
	}
	module = append(module, section(7, vec(exports))...)

	// The start section names one function index; it runs at instantiation,
	// after the exports and before the code section in binary order.
	if shape.start != nil {
		startIdx := n + 3
		if shape.initializer != nil {
			startIdx++
		}
		module = append(module, section(8, uleb(uint64(startIdx)))...)
	}

	rawBodies := [][]byte{lifecycle.Init, lifecycle.Handle, lifecycle.Shutdown}
	var bodies [][]byte
	for i, body := range rawBodies {
		if body == nil && slots[i].name == shape.voidExport {
			body = []byte{0x00, 0x0b} // no locals, end: the void no-op
		} else {
			body = bodyOrDefault(body)
		}
		bodies = append(bodies, append(uleb(uint64(len(body))), body...))
	}
	if shape.initializer != nil {
		bodies = append(bodies, append(uleb(uint64(len(shape.initializer))), shape.initializer...))
	}
	if shape.start != nil {
		bodies = append(bodies, append(uleb(uint64(len(shape.start))), shape.start...))
	}
	module = append(module, section(10, vec(bodies))...)

	if len(chunks) > 0 {
		var segments [][]byte
		for _, chunk := range chunks {
			data := append([]byte{0x00}, I32Const(chunk.Offset)...)
			data = append(data, 0x0b)
			data = append(data, uleb(uint64(len(chunk.Bytes)))...)
			data = append(data, chunk.Bytes...)
			segments = append(segments, data)
		}
		module = append(module, section(11, vec(segments))...)
	}
	return module
}

// bodyOrDefault returns the no-op zero-return lifecycle body for nil.
func bodyOrDefault(body []byte) []byte {
	if body == nil {
		return []byte{0x00, 0x41, 0x00, 0x0b}
	}
	return body
}

// AppendNameSection appends a custom "name" section naming one function, the
// channel wazero quotes verbatim in trap stack traces. Tests attach a forged
// name carrying control bytes to prove guest-derived function names cannot
// forge physical log lines through any error channel: the per-call failure
// line, the boot load return and the Close return (F2, R2-C1).
func AppendNameSection(module []byte, funcIdx int, name string) []byte {
	entry := append(uleb(uint64(funcIdx)), nameBytes(name)...)
	content := append(uleb(1), entry...) // namemap vec with one association
	subsection := append([]byte{0x01}, uleb(uint64(len(content)))...)
	subsection = append(subsection, content...)
	payload := append(nameBytes("name"), subsection...)
	return append(module, section(0, payload)...)
}

// HandleBody wraps call sequences in a lifecycle function body: no locals,
// the calls, then a zero result.
func HandleBody(calls ...[]byte) []byte {
	body := []byte{0x00}
	for _, call := range calls {
		body = append(body, call...)
	}
	body = append(body, I32Const(0)...)
	return append(body, 0x0b)
}

// CallImport emits i32.const ptr; i32.const length; call idx; drop.
func CallImport(idx, ptr, length int) []byte {
	out := I32Const(ptr)
	out = append(out, I32Const(length)...)
	out = append(out, 0x10)
	out = append(out, uleb(uint64(idx))...)
	return append(out, 0x1a)
}

// LoopHandleBody spins forever inside mv_handle: loop void; br 0; end;
// unreachable; end. The trailing unreachable satisfies the ()->i32 export
// signature after the void loop; only the call deadline terminates it.
func LoopHandleBody() []byte {
	return []byte{0x00, 0x03, 0x40, 0x0c, 0x00, 0x0b, 0x00, 0x0b}
}

// TrapHandleBody executes unreachable, trapping the guest on every call.
func TrapHandleBody() []byte {
	return []byte{0x00, 0x00, 0x0b}
}

// I32Const emits one i32.const instruction.
func I32Const(v int) []byte {
	return append([]byte{0x41}, sleb(int64(v))...)
}

func exportBytes(name string, kind byte, index byte) []byte {
	out := nameBytes(name)
	out = append(out, kind, index)
	return out
}

func nameBytes(s string) []byte {
	return append(uleb(uint64(len(s))), []byte(s)...)
}

func section(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, uleb(uint64(len(payload)))...)
	return append(out, payload...)
}

func vec(items [][]byte) []byte {
	out := uleb(uint64(len(items)))
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

func uleb(n uint64) []byte {
	var out []byte
	for {
		part := byte(n & 0x7f)
		n >>= 7
		if n > 0 {
			part |= 0x80
		}
		out = append(out, part)
		if n == 0 {
			return out
		}
	}
}

func sleb(n int64) []byte {
	var out []byte
	for {
		part := byte(n & 0x7f)
		n >>= 7
		if (n == 0 && part&0x40 == 0) || (n == -1 && part&0x40 != 0) {
			return append(out, part)
		}
		out = append(out, part|0x80)
	}
}
