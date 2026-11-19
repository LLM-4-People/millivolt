// Package guest is the Go-native guest API for millivolt plugin ABI v1. The
// portable surface (Host, Guest, Run, ValidateOutput) compiles everywhere so
// guests test natively against sdk/mock; wasm.go adds the WASI adapter that
// binds the same surface to the six host imports.
package guest

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
)

// Host is the capability-bearing boundary a guest may call. Every method
// returns false when the capability was not granted or the payload was out
// of bounds; a guest must tolerate denial rather than failing the event.
// Logs and metrics flow through their own imports; declarations flow only
// through WriteOutput.
type Host interface {
	Log(line string) bool
	EmitMetric(name string, value float64) bool
	HTTPFetch(req v1.HTTPFetchRequest) (*v1.HTTPFetchResponse, bool)
	WriteOutput(doc v1.Output) bool
}

// Guest is the lifecycle a plugin implements. Init and Shutdown are called
// once each; Handle receives one event at a time and returns declarations.
// Observations are emitted through the Host during Handle, never carried in
// the output document.
type Guest interface {
	Init() error
	Handle(v1.Event) (*v1.Output, error)
	Shutdown() error
}

// Run drives one event through a guest and writes its declarations to the
// host. It validates the output against the ABI bounds before any write, so
// an over-cap document is a guest error, not a partial publication. A denied
// write is tolerated: the host counts it and the event still succeeds.
func Run(g Guest, h Host, event v1.Event) (*v1.Output, error) {
	if g == nil || h == nil {
		return nil, fmt.Errorf("guest and host are required")
	}
	out, err := g.Handle(event)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, fmt.Errorf("guest returned a nil output")
	}
	if err := ValidateOutput(out); err != nil {
		return nil, err
	}
	h.WriteOutput(*out)
	return out, nil
}

// ValidateOutput applies every ABI v1 output bound guest-side, mirroring the
// host's refusal rules: an over-cap document is rejected whole, never
// truncated. The mock host reuses this owner so tests and guests preflight
// exactly one implementation.
func ValidateOutput(out *v1.Output) error {
	if out == nil {
		return fmt.Errorf("nil output")
	}
	if len(out.Tools) > v1.MaxDescriptorTools {
		return fmt.Errorf("more than %d tools", v1.MaxDescriptorTools)
	}
	if len(out.Panels) > v1.MaxDescriptorPanels {
		return fmt.Errorf("more than %d panels", v1.MaxDescriptorPanels)
	}
	for _, tool := range out.Tools {
		if tool.Name == "" || len(tool.Name) > v1.MaxDescriptorNameBytes {
			return fmt.Errorf("tool name out of bounds")
		}
		if len(tool.Description) > v1.MaxDescriptorNameBytes || len(tool.Capability) > v1.MaxDescriptorNameBytes {
			return fmt.Errorf("tool descriptor field out of bounds")
		}
	}
	for _, panel := range out.Panels {
		if panel.ID == "" || len(panel.ID) > v1.MaxDescriptorNameBytes {
			return fmt.Errorf("panel id out of bounds")
		}
		if len(panel.Title) > v1.MaxDescriptorNameBytes {
			return fmt.Errorf("panel title out of bounds")
		}
		if len(panel.Data) > v1.MaxPanelDataEntries {
			return fmt.Errorf("too many panel data entries")
		}
		for key, value := range panel.Data {
			if key == "" || len(key) > v1.MaxPanelDataKeyBytes || len(value) > v1.MaxPanelDataValueBytes {
				return fmt.Errorf("panel data entry out of bounds")
			}
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("output is not encodable: %w", err)
	}
	if len(raw) > v1.MaxMessageBytes {
		return fmt.Errorf("output exceeds %d bytes", v1.MaxMessageBytes)
	}
	return nil
}

// BoundText truncates one string to at most maxBytes bytes on a rune
// boundary, so guest display values stay inside the descriptor bounds
// without splitting UTF-8 sequences.
func BoundText(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
