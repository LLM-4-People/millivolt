package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestParseOperatorTrustedProxy pins the one parse owner the load validation
// and the gate's live resolver share: every accepted shape canonicalizes to
// the prefix the gate compares against, and every dead or ambiguous shape is
// refused with a key-named error (addresses are not secrets, so the entry is
// echoed verbatim).
func TestParseOperatorTrustedProxy(t *testing.T) {
	for _, tc := range []struct{ name, entry, want string }{
		{"bare IPv4 becomes a host prefix", "127.0.0.1", "127.0.0.1/32"},
		{"bare IPv6 becomes a host prefix", "::1", "::1/128"},
		{"IPv4 CIDR", "10.0.0.0/8", "10.0.0.0/8"},
		{"IPv6 CIDR", "2001:db8::/32", "2001:db8::/32"},
		{"host bits are masked", "10.0.0.1/8", "10.0.0.0/8"},
		{"v4-mapped bare address folds to IPv4", "::ffff:127.0.0.1", "127.0.0.1/32"},
		{"loopback network", "127.0.0.0/8", "127.0.0.0/8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix, err := ParseOperatorTrustedProxy(tc.entry)
			if err != nil {
				t.Fatalf("ParseOperatorTrustedProxy(%q): %v", tc.entry, err)
			}
			if prefix.String() != tc.want {
				t.Fatalf("ParseOperatorTrustedProxy(%q) = %s, want %s", tc.entry, prefix, tc.want)
			}
		})
	}
	for _, tc := range []struct{ name, entry string }{
		{"empty", ""},
		{"whitespace only", "   "},
		{"hostname", "proxy.example.com"},
		{"garbage", "not-an-ip"},
		{"padded address", " 127.0.0.1"},
		{"host and port", "127.0.0.1:8080"},
		{"zoned address", "fe80::1%eth0"},
		{"bad CIDR bits", "10.0.0.0/33"},
		{"bad IPv6 CIDR bits", "2001:db8::/129"},
		{"double prefix", "10.0.0.0/8/8"},
		{"v4-mapped CIDR", "::ffff:127.0.0.1/128"},
		{"v4-mapped network CIDR", "::ffff:0:0/96"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseOperatorTrustedProxy(tc.entry)
			if err == nil {
				t.Fatalf("ParseOperatorTrustedProxy(%q) was accepted", tc.entry)
			}
			if !strings.Contains(err.Error(), "operator_trusted_proxies") {
				t.Fatalf("error does not name the key: %v", err)
			}
		})
	}
}

// TestOperatorTrustedProxiesValidated drives the list-level policy through the
// same load boundary allowed_base_urls uses: an invalid entry fails the
// lenient read AND the boot repair (fail-closed key, never dropped to the
// empty default), duplicates after normalization are refused, and the count
// cap is reject-not-clamp.
func TestOperatorTrustedProxiesValidated(t *testing.T) {
	bad := []struct{ name, entry, wantErr string }{
		{"hostname", "proxy.example.com",
			`operator_trusted_proxies: "proxy.example.com" must be an IP address or CIDR prefix`},
		{"garbage", "not-an-ip",
			`operator_trusted_proxies: "not-an-ip" must be an IP address or CIDR prefix`},
		{"empty entry", "",
			`operator_trusted_proxies: entry must not be empty or only whitespace`},
		{"zoned address", "fe80::1%eth0",
			`operator_trusted_proxies: "fe80::1%eth0" must not carry a zone`},
		{"v4-mapped CIDR", "::ffff:127.0.0.1/128",
			`operator_trusted_proxies: "::ffff:127.0.0.1/128" must use the plain IPv4 spelling`},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			yamlText := "operator_trusted_proxies:\n  - " + strconv.Quote(tc.entry) + "\n"
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, []byte(yamlText), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadFile(p)
			if err == nil {
				t.Fatalf("LoadFile accepted bad operator_trusted_proxies entry %q", tc.entry)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadFile error = %q, want %q", err, tc.wantErr)
			}
			if _, _, err := LoadFileRepair(p); err == nil {
				t.Fatalf("LoadFileRepair accepted bad operator_trusted_proxies entry %q", tc.entry)
			}
		})
	}
	// Duplicates are compared after normalization: two spellings of one
	// network are ambiguous debris, not extra trust.
	for _, tc := range []struct {
		name    string
		entries []string
	}{
		{"exact duplicate", []string{"127.0.0.1/32", "127.0.0.1/32"}},
		{"bare vs host prefix", []string{"127.0.0.1", "127.0.0.1/32"}},
		{"mapped vs plain", []string{"::ffff:127.0.0.1", "127.0.0.1"}},
		{"host bits vs network", []string{"10.0.0.1/8", "10.0.0.0/8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			c.OperatorTrustedProxies = tc.entries
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), "duplicates prefix") {
				t.Fatalf("Validate(%v) = %v, want the duplicate rejection", tc.entries, err)
			}
		})
	}
	// The cap is reject-not-clamp: exactly the cap loads, one more fails.
	atCap := make([]string, 0, OperatorTrustedProxiesMax)
	for i := range OperatorTrustedProxiesMax {
		atCap = append(atCap, "10.0."+strconv.Itoa(i)+".1")
	}
	c := Default()
	c.OperatorTrustedProxies = atCap
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate at the %d-entry cap: %v", OperatorTrustedProxiesMax, err)
	}
	c.OperatorTrustedProxies = append(atCap, "10.1.0.1")
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "at most "+strconv.Itoa(OperatorTrustedProxiesMax)) {
		t.Fatalf("Validate over the cap = %v, want the count rejection", err)
	}
	// The Settings POST shape keeps explicit empty entries (asStrings), and
	// Validate must refuse them rather than silently widening trust.
	c = Default()
	if err := c.Apply(map[string]any{"operator_trusted_proxies": []any{"127.0.0.1/32", ""}}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := c.Validate(); err == nil {
		t.Fatal("Validate accepted an explicit empty entry from the Settings shape")
	}
	// Valid lists load and survive the write/read round trip.
	c = Default()
	c.OperatorTrustedProxies = []string{"127.0.0.1/32", "::1/128", "10.0.0.0/8"}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid list rejected: %v", err)
	}
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := WriteFile(p, c); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFile(p)
	if err != nil {
		t.Fatalf("LoadFile of a written valid list: %v", err)
	}
	if strings.Join(got.OperatorTrustedProxies, ",") != strings.Join(c.OperatorTrustedProxies, ",") {
		t.Fatalf("round trip lost the list: %v", got.OperatorTrustedProxies)
	}
}

// TestOperatorTrustedProxiesSchemaPublishesCap keeps the schema/API and
// generated operator guidance aligned with the validation owner's count cap.
func TestOperatorTrustedProxiesSchemaPublishesCap(t *testing.T) {
	field := FieldByKey("operator_trusted_proxies")
	if field == nil {
		t.Fatal("operator_trusted_proxies missing from Schema()")
	}
	if field.Max == nil || *field.Max != OperatorTrustedProxiesMax {
		t.Fatalf("operator_trusted_proxies Max = %v, want %d", field.Max, OperatorTrustedProxiesMax)
	}
	wantRange := "<= " + strconv.Itoa(OperatorTrustedProxiesMax)
	if got := field.RangeText(); got != wantRange {
		t.Fatalf("operator_trusted_proxies RangeText() = %q, want %q", got, wantRange)
	}
	wantHelp := "At most " + strconv.Itoa(OperatorTrustedProxiesMax) + " entries"
	if !strings.Contains(field.Help, wantHelp) {
		t.Fatalf("operator_trusted_proxies Help omits %q: %s", wantHelp, field.Help)
	}
}
