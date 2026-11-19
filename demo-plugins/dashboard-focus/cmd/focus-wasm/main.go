//go:build wasip1 && wasm

// Command focus-wasm is the WASI adapter for the dashboard-focus demo. The
// SDK owns the six host imports, the total-size buffer contract and the
// event loop; this file only wires the guest lifecycle.
package main

import (
	dashboardfocus "github.com/LLM-4-People/millivolt/demo-plugins/dashboard-focus"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
)

var plugin *dashboardfocus.Plugin

//go:wasmexport mv_init
func mvInit() int32 {
	plugin = dashboardfocus.New()
	plugin.SetHost(guest.WasmHost{})
	return guest.Init(plugin)
}

//go:wasmexport mv_handle
func mvHandle() int32 {
	return guest.Handle(plugin)
}

//go:wasmexport mv_shutdown
func mvShutdown() int32 {
	return guest.Shutdown(plugin)
}

func main() {}
