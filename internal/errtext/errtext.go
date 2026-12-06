// Package errtext owns the one C0/DEL neutralization for external error text
// before it reaches a host log, stderr or audit sink. The leaf imports only
// the standard library: plugins already imports config for the rule-pack
// adapter, so a shared escape owner must sit below both (the boundedread
// import-direction precedent).
package errtext

import (
	"fmt"
	"strings"
)

// ControlBytes is the C0 + DEL set the external text channels neutralize:
// guest or external text must never forge physical log lines or drive the
// terminal an operator tails (F2, R2-C1). The raw-line contract refuses them
// whole; error text escapes them to visible spellings.
const ControlBytes = "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f" +
	"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x7f"

// Escape returns err's message with every ControlBytes character replaced by
// a visible escape spelling, so a crafted name or value carrying newlines
// cannot forge physical log lines, including operator-action audit shapes
// that bypass the audit owner's own quoting. Trusted host formatting keeps
// its own newlines: callers escape the external error, never the whole
// formatted line. A nil error returns "". Escaping is idempotent: the escape
// spellings themselves carry no control bytes.
func Escape(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		b := text[i]
		if strings.IndexByte(ControlBytes, b) < 0 {
			out.WriteByte(b)
			continue
		}
		switch b {
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			fmt.Fprintf(&out, `\x%02x`, b)
		}
	}
	return out.String()
}
