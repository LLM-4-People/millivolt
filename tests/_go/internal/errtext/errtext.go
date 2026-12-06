package errtext

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestControlBytesIsTheC0AndDELSet pins the neutralized set: every C0 control
// byte plus DEL, nothing else. A narrowed set would let a control byte forge
// physical lines; a widened set would escape printable diagnostics.
func TestControlBytesIsTheC0AndDELSet(t *testing.T) {
	if len(ControlBytes) != 33 {
		t.Fatalf("ControlBytes has %d bytes, want the 32 C0 bytes plus DEL", len(ControlBytes))
	}
	for b := 0; b < 0x20; b++ {
		if !strings.ContainsRune(ControlBytes, rune(b)) {
			t.Fatalf("ControlBytes omits C0 byte %#x", b)
		}
	}
	if !strings.ContainsRune(ControlBytes, 0x7f) {
		t.Fatal("ControlBytes omits DEL")
	}
	for _, b := range []byte{0x20, 0x7e, 0x80, 0xff} {
		if strings.IndexByte(ControlBytes, b) >= 0 {
			t.Fatalf("ControlBytes wrongly includes printable/non-C0 byte %#x", b)
		}
	}
}

// TestEscapeNeutralizesEveryControlByte is the owner contract: each control
// byte becomes its visible spelling, printable text (including multibyte
// UTF-8) passes through unchanged, and the result carries no raw control
// byte, so external text can never forge a physical log line.
func TestEscapeNeutralizesEveryControlByte(t *testing.T) {
	for i := 0; i < len(ControlBytes); i++ {
		b := ControlBytes[i]
		var want string
		switch b {
		case '\n':
			want = `\n`
		case '\r':
			want = `\r`
		case '\t':
			want = `\t`
		default:
			want = fmt.Sprintf(`\x%02x`, b)
		}
		got := Escape(errors.New("before" + string(b) + "after"))
		if got != "before"+want+"after" {
			t.Fatalf("Escape(%#x) = %q, want %q", b, got, "before"+want+"after")
		}
		if strings.ContainsAny(got, ControlBytes) {
			t.Fatalf("Escape(%#x) left a raw control byte: %q", b, got)
		}
	}
	cases := []struct {
		name string
		text string
		want string
	}{
		{"printable identity", "plain diagnostic 0123 ~!@", "plain diagnostic 0123 ~!@"},
		{"utf8 identity", "café 日本語 🔒", "café 日本語 🔒"},
		{"empty", "", ""},
		{"forged audit line", "x\naudit: plugin_install outcome=\"ok\" id=\"backdoor\" #",
			`x\naudit: plugin_install outcome="ok" id="backdoor" #`},
		{"mixed controls", "a\rb\tc\x00d\x1be\x7ff", `a\rb\tc\x00d\x1be\x7ff`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Escape(errors.New(tc.text)); got != tc.want {
				t.Fatalf("Escape(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

// TestEscapeNilAndIdempotent pins the two composition facts callers rely on:
// a nil error escapes to the empty string, and escaping already-escaped text
// is a no-op, so layered owners (trustRefusal then the apply boundary) never
// double-spell a diagnostic.
func TestEscapeNilAndIdempotent(t *testing.T) {
	if got := Escape(nil); got != "" {
		t.Fatalf("Escape(nil) = %q, want empty", got)
	}
	for _, text := range []string{
		"x\naudit: plugin_install outcome=\"ok\" #",
		"a\rb\tc\x00d\x1be\x7ff",
		"plain",
	} {
		once := Escape(errors.New(text))
		if twice := Escape(errors.New(once)); twice != once {
			t.Fatalf("Escape is not idempotent for %q: %q then %q", text, once, twice)
		}
	}
}
