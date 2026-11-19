package plugins

// This file builds tiny valid core-WASM modules by hand so the runtime tests
// need no external WASM toolchain. Every host import shares the ABI v1
// (i32, i32) -> i32 shape; the guest exports the three lifecycle functions
// plus its memory. Data chunks land at fixed guest offsets the test bodies
// reference, and guest buffers live at guestBufferOffset, far above any
// fixture payload.

const guestBufferOffset = 4096

var fixtureResponse = []byte(`{"panels":[{"id":"fixture","title":"Fixture panel","data":{"status":"ok"}}]}`)

type dataChunk struct {
	offset int
	bytes  []byte
}

// fixtureModule is the base guest: it imports only mv_write_output and
// publishes fixtureResponse on every mv_handle call.
func fixtureModule() []byte {
	return fixtureModuleWith([]string{"mv_write_output"},
		handleBody(callImport(0, 0, len(fixtureResponse))),
		[]dataChunk{{0, fixtureResponse}})
}

// fixtureModuleWith assembles one guest around the given host imports, a
// custom mv_handle body and data segments. Import indices follow the slice
// order, so callImport(n, ...) addresses imports[n].
func fixtureModuleWith(imports []string, handle []byte, chunks []dataChunk) []byte {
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

	initBody := []byte{0x00, 0x41, 0x00, 0x0b}
	bodies := [][]byte{
		append(uleb(uint64(len(initBody))), initBody...),
		append(uleb(uint64(len(handle))), handle...),
		append(uleb(uint64(len(initBody))), initBody...),
	}
	module = append(module, section(10, vec(bodies))...)

	if len(chunks) > 0 {
		var segments [][]byte
		for _, chunk := range chunks {
			data := append([]byte{0x00}, i32Const(chunk.offset)...)
			data = append(data, 0x0b)
			data = append(data, uleb(uint64(len(chunk.bytes)))...)
			data = append(data, chunk.bytes...)
			segments = append(segments, data)
		}
		module = append(module, section(11, vec(segments))...)
	}
	return module
}

// handleBody wraps call sequences in the mv_handle function body: no locals,
// the calls, then a zero result.
func handleBody(calls ...[]byte) []byte {
	body := []byte{0x00}
	for _, call := range calls {
		body = append(body, call...)
	}
	body = append(body, i32Const(0)...)
	return append(body, 0x0b)
}

// callImport emits i32.const ptr; i32.const length; call idx; drop.
func callImport(idx, ptr, length int) []byte {
	out := i32Const(ptr)
	out = append(out, i32Const(length)...)
	out = append(out, 0x10)
	out = append(out, uleb(uint64(idx))...)
	return append(out, 0x1a)
}

// loopHandleBody spins forever inside mv_handle: loop void; br 0; end;
// unreachable; end. The trailing unreachable satisfies the ()->i32 export
// signature after the void loop; only the call deadline terminates it.
func loopHandleBody() []byte {
	return []byte{0x00, 0x03, 0x40, 0x0c, 0x00, 0x0b, 0x00, 0x0b}
}

// trapHandleBody executes unreachable, trapping the guest on every call.
func trapHandleBody() []byte {
	return []byte{0x00, 0x00, 0x0b}
}

func i32Const(v int) []byte {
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
