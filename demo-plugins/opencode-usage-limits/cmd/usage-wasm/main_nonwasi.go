//go:build !wasip1 || !wasm

// Native stub so go build/vet ./... cover this package on the host platform;
// the real adapter only exists for wasip1/wasm.
package main

func main() {}
