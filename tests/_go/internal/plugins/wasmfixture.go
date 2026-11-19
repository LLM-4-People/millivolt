package plugins

import "github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"

// The fixture builders live in internal/plugins/wasmfixture, the one owner
// every test package that needs a real guest shares (the restart-handoff
// shutdown regression in cmd/proxy builds its counting guest from the same
// source). These aliases keep the package-private spellings the suite was
// written with; no assembly logic lives here anymore.

const guestBufferOffset = wasmfixture.GuestBufferOffset

var fixtureResponse = wasmfixture.Response()

type dataChunk = wasmfixture.DataChunk

func fixtureModule() []byte { return wasmfixture.Module() }

func fixtureModuleWith(imports []string, handle []byte, chunks []dataChunk) []byte {
	return wasmfixture.ModuleWith(imports, handle, chunks)
}

func handleBody(calls ...[]byte) []byte { return wasmfixture.HandleBody(calls...) }

func callImport(idx, ptr, length int) []byte { return wasmfixture.CallImport(idx, ptr, length) }

func loopHandleBody() []byte { return wasmfixture.LoopHandleBody() }

func trapHandleBody() []byte { return wasmfixture.TrapHandleBody() }
