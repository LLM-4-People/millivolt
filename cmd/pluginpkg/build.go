package main

import (
	"fmt"
	"os"
	"os/exec"
)

// GuestBuildMode is the one build-mode fact for the WASI guest: the producer
// compiles a reactor, and every reference that names the mode renders it from
// this owner (the skill references derive it; the standalone contract and the
// hand-written guides are contract-pinned to it by the schema tests, R3-C8).
const GuestBuildMode = "c-shared"

// buildGuest compiles the demo's WASI adapter. The toolchain follows the
// module's go.mod directive through the inherited GOTOOLCHAIN; -trimpath
// and -buildvcs=false remove checkout identity from the binary so identical
// sources produce identical bytes. GuestBuildMode builds a reactor: the core
// host initializes it through _initialize, while a command-mode _start would
// run main and exit the module before mv_init.
//
// The linker stamps the guest's PluginVersion variable from plugin.json
// when the demo declares one, so the version a panel reports and the version
// the manifest declares have exactly one owner.
func buildGuest(dir, mainPkg, out, modulePath, version string) error {
	args := []string{
		"build", "-mod=readonly", "-trimpath", "-buildvcs=false",
		"-buildmode=" + GuestBuildMode,
		"-ldflags", "-X " + modulePath + ".PluginVersion=" + version,
		"-o", out, mainPkg,
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go build %s: %w\n%s", mainPkg, err, output)
	}
	return nil
}
