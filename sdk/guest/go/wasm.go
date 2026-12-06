//go:build wasip1 && wasm

package guest

import (
	"encoding/json"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
)

// The six ABI v1 host imports, declared once for every Go guest. Each has
// the (i32, i32) -> i32 wire shape; Denied is the refusal sentinel.
//
//go:wasmimport env mv_read_input
func mvReadInput(ptr *byte, capacity uint32) uint32

//go:wasmimport env mv_write_output
func mvWriteOutput(ptr *byte, length uint32) uint32

//go:wasmimport env mv_log
func mvLog(ptr *byte, length uint32) uint32

//go:wasmimport env mv_emit_metric
func mvEmitMetric(ptr *byte, length uint32) uint32

//go:wasmimport env mv_http_fetch_request
func mvHTTPRequest(ptr *byte, length uint32) uint32

//go:wasmimport env mv_http_fetch_response
func mvHTTPResponse(ptr *byte, capacity uint32) uint32

// WasmHost implements Host against the ABI imports. It is stateless: the
// core host keeps per-call state on its side, so concurrent-free guest calls
// share nothing here.
type WasmHost struct{}

func (WasmHost) Log(line string) bool {
	if line == "" || len(line) > v1.MaxLogBytes {
		return false
	}
	raw := []byte(line)
	return mvLog(&raw[0], uint32(len(raw))) == 0
}

func (WasmHost) EmitMetric(name string, value float64) bool {
	raw, err := json.Marshal(v1.MetricObservation{Name: name, Value: value})
	if err != nil || len(raw) == 0 || len(raw) > v1.MaxMetricDocBytes {
		return false
	}
	return mvEmitMetric(&raw[0], uint32(len(raw))) == 0
}

func (WasmHost) HTTPFetch(req v1.HTTPFetchRequest) (*v1.HTTPFetchResponse, bool) {
	raw, err := json.Marshal(req)
	if err != nil || len(raw) == 0 || len(raw) > v1.MaxFetchRequestBytes {
		return nil, false
	}
	if mvHTTPRequest(&raw[0], uint32(len(raw))) != 0 {
		return nil, false
	}
	body, ok := readTotal(mvHTTPResponse, &fetchScratch)
	if !ok {
		return nil, false
	}
	var out v1.HTTPFetchResponse
	if json.Unmarshal(body, &out) != nil {
		return nil, false
	}
	return &out, true
}

func (WasmHost) WriteOutput(doc v1.Output) bool {
	raw, err := json.Marshal(doc)
	if err != nil || len(raw) == 0 || len(raw) > v1.MaxMessageBytes {
		return false
	}
	return mvWriteOutput(&raw[0], uint32(len(raw))) == 0
}

// Scratch buffers grow to the total size the host reports and are reused
// across calls; a guest is single-threaded inside one instance.
var (
	inputScratch = make([]byte, 4096)
	fetchScratch = make([]byte, 4096)
)

// readTotal implements the total-size buffer contract: call with the current
// capacity, and when the host reports a larger total, grow once and call
// again. A refusal or an inconsistent second read fails the read.
func readTotal(call func(*byte, uint32) uint32, scratch *[]byte) ([]byte, bool) {
	buffer := *scratch
	total := call(&buffer[0], uint32(len(buffer)))
	if total == v1.Denied {
		return nil, false
	}
	if uint(total) > uint(len(buffer)) {
		if uint(total) > v1.MaxMessageBytes {
			return nil, false
		}
		buffer = make([]byte, total)
		*scratch = buffer
		if again := call(&buffer[0], uint32(len(buffer))); again != total {
			return nil, false
		}
	}
	return buffer[:total], true
}

// Init runs the guest's Init once at load. Nonzero returns are guest
// failures the host records without retrying.
func Init(g Guest) int32 {
	if g == nil {
		return 1
	}
	if err := g.Init(); err != nil {
		return 2
	}
	return 0
}

// Handle reads one event under the total-size contract, drives the guest,
// and writes its declarations. A denied host call is tolerated; only a
// malformed event or an out-of-bounds output fails the call.
func Handle(g Guest) int32 {
	if g == nil {
		return 3
	}
	raw, ok := readTotal(mvReadInput, &inputScratch)
	if !ok {
		return 4
	}
	var event v1.Event
	if err := json.Unmarshal(raw, &event); err != nil {
		return 5
	}
	if _, err := Run(g, WasmHost{}, event); err != nil {
		return 6
	}
	return 0
}

// Shutdown runs the guest's Shutdown once at unload.
func Shutdown(g Guest) int32 {
	if g == nil {
		return 0
	}
	if err := g.Shutdown(); err != nil {
		return 1
	}
	return 0
}
