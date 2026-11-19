// Package wasmfixture builds tiny valid core-WASM guests by hand so every
// test package that needs a real plugin runtime shares one fixture owner and
// no external WASM toolchain. Every host import shares the ABI v1
// (i32, i32) -> i32 shape; the guest exports the three lifecycle functions
// plus its memory. Data chunks land at fixed guest offsets the test bodies
// reference, and guest buffers live at GuestBufferOffset, far above any
// fixture payload.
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
	module := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}

	writeFunc := append([]byte{0x60}, vec([][]byte{{0x7f}, {0x7f}})...)
	writeFunc = append(writeFunc, vec([][]byte{{0x7f}})...)
	lifecycleFunc := append([]byte{0x60}, vec(nil)...)
	lifecycleFunc = append(lifecycleFunc, vec([][]byte{{0x7f}})...)
	module = append(module, section(1, vec([][]byte{writeFunc, lifecycleFunc}))...)

	var impEntries [][]byte
	for _, name := range imports {
		imp := append(nameBytes("env"), nameBytes(name)...)
		imp = append(imp, 0x00, 0x00)
		impEntries = append(impEntries, imp)
	}
	module = append(module, section(2, vec(impEntries))...)

	module = append(module, section(3, vec([][]byte{{0x01}, {0x01}, {0x01}}))...)
	module = append(module, section(5, vec([][]byte{{0x00, 0x01}}))...)

	n := len(imports)
	exports := [][]byte{
		exportBytes("mv_init", 0, byte(n)),
		exportBytes("mv_handle", 0, byte(n+1)),
		exportBytes("mv_shutdown", 0, byte(n+2)),
		exportBytes("memory", 2, 0),
	}
	module = append(module, section(7, vec(exports))...)

	noopBody := []byte{0x00, 0x41, 0x00, 0x0b}
	shutdownBody := shutdown
	if shutdownBody == nil {
		shutdownBody = noopBody
	}
	bodies := [][]byte{
		append(uleb(uint64(len(noopBody))), noopBody...),
		append(uleb(uint64(len(handle))), handle...),
		append(uleb(uint64(len(shutdownBody))), shutdownBody...),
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
