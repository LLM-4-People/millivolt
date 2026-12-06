// Package guest is the Go-native guest API for millivolt plugin ABI v1. The
// portable surface (Host, Guest, Run, ValidateOutput) compiles everywhere so
// guests test natively against sdk/mock; wasm.go adds the WASI adapter that
// binds the same surface to the six host imports.
package guest

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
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

// CleanLogLine neutralizes every C0 control, DEL and Unicode format control
// (category Cf) to a space so a guest log line stays inside the ABI raw-line
// contract: the host refuses any of them whole, and tracked labels can carry
// arbitrary bytes.
// This is the one guest-side log sanitizer every demo and plugin reads (B8).
// The refused lines it must neutralize have one owner, the log_refusal table
// in abi/v1/schema.json (log_refusal_vectors.json), which the mock and the
// core host tests both read.
func CleanLogLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
}

// MaxListItems is the shared compact-list presentation bound: at most this
// many entries, then a "+N" overflow marker. It is a presentation choice,
// not an ABI wire cap; the descriptor byte bound still applies through
// BoundText at the call site.
const MaxListItems = 5

// CompactList renders at most MaxListItems values joined by ", " with a "+N"
// marker for the remainder, bounded to maxBytes on a rune boundary. An empty
// list renders "none". Both demo panels read this one owner (B8).
func CompactList(values []string, maxBytes int) string {
	if len(values) == 0 {
		return "none"
	}
	items := append([]string(nil), values...)
	if len(items) > MaxListItems {
		items = append(items[:MaxListItems:MaxListItems], fmt.Sprintf("+%d", len(values)-MaxListItems))
	}
	return BoundText(strings.Join(items, ", "), maxBytes)
}
