//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !illumos

package plugins

// The supported platforms implement the kernel directory claim in
// claim_unix.go. Elsewhere the product keeps its historical single-writer
// convention rather than introducing a lock implementation with unverified
// platform semantics.

func ClaimDir(string) error { return nil }

func ReleaseDir(string) error { return nil }
