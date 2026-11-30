package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadFileRepairDropsBrokenKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	raw := "max_retries: 3\nmax_retriez: 9\n"
	if err := os.WriteFile(p, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	c, skipped, err := LoadFileRepair(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxRetries != 3 {
		t.Fatalf("repaired config max_retries=%d", c.MaxRetries)
	}
	joined := strings.Join(skipped, ",")
	if !strings.Contains(joined, "max_retriez") {
		t.Fatalf("skipped = %v", skipped)
	}
	body, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte("max_retriez")) {
		t.Fatalf("repaired file still contains dropped keys:\n%s", body)
	}
	if !bytes.Contains(body, []byte("max_retries: 3\n")) {
		t.Fatalf("repaired file lost the valid override:\n%s", body)
	}
}

// TestLoadFileRepairSalvagesFailClosedKeys pins the repair of a document the
// YAML parser rejected: the bind address, the origin allowlist and the
// operator trust list are the boundaries whose loss silently widens exposure,
// so they are salvaged from the debris and applied over the defaults, and the
// boot log names them.
func TestLoadFileRepairSalvagesFailClosedKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	raw := "listen: \"127.0.0.1:9090\"\nallowed_base_urls:\n  - https://api.example.com\n  - https://alt.example.com:8443\noperator_trusted_proxies:\n  - 127.0.0.1/32\n  - ::1/128\nmax_retries: [broken\n"
	if err := os.WriteFile(p, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	c, skipped, err := LoadFileRepair(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:9090" {
		t.Fatalf("salvaged listen = %q, want 127.0.0.1:9090", c.Listen)
	}
	want := []string{"https://api.example.com", "https://alt.example.com:8443"}
	if !reflect.DeepEqual(c.AllowedBaseURLs, want) {
		t.Fatalf("salvaged allowlist = %v, want %v", c.AllowedBaseURLs, want)
	}
	wantProxies := []string{"127.0.0.1/32", "::1/128"}
	if !reflect.DeepEqual(c.OperatorTrustedProxies, wantProxies) {
		t.Fatalf("salvaged trust list = %v, want %v", c.OperatorTrustedProxies, wantProxies)
	}
	joined := strings.Join(skipped, ",")
	if !strings.Contains(joined, skippedUnparseable) || !strings.Contains(joined, "listen"+skippedSalvaged) ||
		!strings.Contains(joined, "allowed_base_urls"+skippedSalvaged) ||
		!strings.Contains(joined, "operator_trusted_proxies"+skippedSalvaged) {
		t.Fatalf("skipped = %v, want the unparseable marker and all three salvaged keys", skipped)
	}
	// The rewritten document is valid and carries every boundary.
	got, err := LoadFile(p)
	if err != nil {
		t.Fatalf("rewritten config is unreadable: %v", err)
	}
	if got.Listen != c.Listen || !reflect.DeepEqual(got.AllowedBaseURLs, want) ||
		!reflect.DeepEqual(got.OperatorTrustedProxies, wantProxies) {
		t.Fatalf("rewritten config lost the salvaged boundaries: %+v", got)
	}
	if _, err := os.Stat(p + invalidConfigSuffix); err != nil {
		t.Fatalf("quarantined source missing: %v", err)
	}
}

// TestLoadFileRepairUnsalvageableFailClosedKeyFailsBoot pins the other half: a
// fail-closed key the debris names but cannot yield fails boot instead of
// widening to the default, and the source stays in place for the operator.
func TestLoadFileRepairUnsalvageableFailClosedKeyFailsBoot(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"listen without a value", "listen:\nmax_retries: [broken\n"},
		{"allowlist without a value", "allowed_base_urls:\nmax_retries: [broken\n"},
		{"listen of the wrong type", "listen: [127.0.0.1, 9090]\nmax_retries: [broken\n"},
		{"invalid allowlist entry", "allowed_base_urls:\n  - api.openai.com\nmax_retries: [broken\n"},
		{"trust list without a value", "operator_trusted_proxies:\nmax_retries: [broken\n"},
		{"invalid trust list entry", "operator_trusted_proxies:\n  - proxy.example.com\nmax_retries: [broken\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, []byte(tc.raw), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, skipped, err := LoadFileRepair(p)
			if err == nil || cfg != nil || skipped != nil {
				t.Fatalf("LoadFileRepair() = %+v, %v, %v; want the failed salvage rejected", cfg, skipped, err)
			}
			got, rerr := os.ReadFile(p)
			if rerr != nil || !bytes.Equal(got, []byte(tc.raw)) {
				t.Fatalf("failed salvage rewrote the source: %v %q", rerr, got)
			}
			if _, serr := os.Stat(p + invalidConfigSuffix); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("failed salvage moved the source aside: %v", serr)
			}
		})
	}
}

// Boot repair must not manufacture a default for an invalid recognized value:
// that is policy, not debris. The source stays byte-identical for the operator
// to fix, including a mixed valid/invalid SSRF allowlist (the whole field is
// one value; salvaging the valid prefix is not a valid policy).
func TestLoadFileRepairRejectsInvalidValueWithoutRewrite(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"invalid history size", "max_retries: 3\nmax_retriez: 9\nhistory_size: 0\n"},
		{"mixed allowlist", "allowed_base_urls:\n  - https://api.example.com\n  - api.openai.com\n"},
		{"mixed trust list", "operator_trusted_proxies:\n  - 127.0.0.1/32\n  - proxy.example.com\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, []byte(tc.raw), 0o644); err != nil {
				t.Fatal(err)
			}
			if cfg, skipped, err := LoadFileRepair(p); err == nil || cfg != nil || skipped != nil {
				t.Fatalf("LoadFileRepair() = %+v, %v, %v; want the invalid value rejected", cfg, skipped, err)
			}
			got, err := os.ReadFile(p)
			if err != nil || !bytes.Equal(got, []byte(tc.raw)) {
				t.Fatalf("repair rewrote the invalid source: %v %q", err, got)
			}
			if _, err := os.Stat(p + invalidConfigSuffix); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("repair moved the invalid source aside: %v", err)
			}
		})
	}
}

func TestLoadFileRepairUnparseable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	raw := []byte("unknown-setting: [\n")
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	c, skipped, err := LoadFileRepair(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 1 || skipped[0] != skippedUnparseable {
		t.Fatalf("skipped = %v", skipped)
	}
	if !reflect.DeepEqual(c.Map(), Default().Map()) {
		t.Fatal("unparseable repair must yield defaults")
	}
	preserved, err := os.ReadFile(p + invalidConfigSuffix)
	if err != nil || !bytes.Equal(preserved, raw) {
		t.Fatalf("invalid original not preserved: %v %q", err, preserved)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("replacement file missing: %v", err)
	}
	got, err := LoadFile(p)
	if err != nil {
		t.Fatalf("repaired file still unreadable: %v", err)
	}
	if !reflect.DeepEqual(got.Map(), Default().Map()) {
		t.Fatal("replacement file is not Default()")
	}
}

func TestLoadFileSkipsExtraDocuments(t *testing.T) {
	for _, contents := range []string{
		"max_retries: 1\n---\nmax_retries: 2\n",
		"max_retries: 1\n---\n",
		"max_retries: 1\n...\ninvalid [",
	} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		raw := []byte(contents)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadFile(path)
		if err != nil {
			t.Fatalf("extra document %q: %v", contents, err)
		}
		if c.MaxRetries != 1 {
			t.Fatalf("extra document %q applied max_retries=%d, want first-document 1", contents, c.MaxRetries)
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("LoadFile rewrote extra documents: %v %q", err, got)
		}
		repaired, skipped, err := LoadFileRepair(path)
		if err != nil {
			t.Fatalf("repair extra document %q: %v", contents, err)
		}
		if repaired.MaxRetries != 1 {
			t.Fatalf("repair extra document %q applied max_retries=%d", contents, repaired.MaxRetries)
		}
		if !strings.Contains(strings.Join(skipped, ","), skippedExtraDocument) {
			t.Fatalf("repair extra document %q skipped=%v", contents, skipped)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		if err := WriteYAML(&want, repaired); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body, want.Bytes()) {
			t.Fatalf("repair extra document %q did not write the cleaned snapshot", contents)
		}
		if bytes.Contains(body, []byte("max_retries: 2\n")) {
			t.Fatalf("repaired file kept the extra document value:\n%s", body)
		}
	}
}

// allowed_base_urls entries feed a plain byte-PREFIX match at runtime
// (internal/proxy's `allowed`) against client base URLs that are
// trailing-slash-trimmed and can never carry userinfo, query, or fragment
// (the proxy rejects those at the request boundary). So besides the
// scheme-less typo, four more dead forms would load cleanly and then
// silently deny every request - a trailing slash (no trimmed base can be
// longer than the entry), userinfo (also persists credentials in the
// config), a query/fragment suffix, and a non-lowercase host (the match is
// byte-sensitive, so it only ever matches byte-identical client casing).
// A BARE trailing "?" or "#" is exactly as dead (the request boundary
// rejects any base URL carrying either byte) but parses to an EMPTY
// RawQuery/Fragment, so it slipped past the parsed-field checks. All
// rejected at the load boundary with a clear error; well-formed entries
// (including path suffixes and IPv6 hosts) load.
func TestLoadFileStrictFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"invalid allowlist", "allowed_base_urls:\n  - api.openai.com\n"},
		{"mixed allowlist", "allowed_base_urls:\n  - https://api.example.com\n  - api.openai.com\n"},
		{"invalid trust list", "operator_trusted_proxies:\n  - proxy.example.com\n"},
		{"mixed trust list", "operator_trusted_proxies:\n  - 127.0.0.1/32\n  - proxy.example.com\n"},
		{"invalid listen", "listen: 8080\n"},
		{"invalid history size", "history_size: 0\n"},
		{"syntax error", "listen: [\n"},
		{"nested duplicate", "providers:\n  alpha:\n    models_path: a\n    models_path: b\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "strict.yaml")
			if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := LoadFileStrict(p); err == nil {
				t.Fatalf("LoadFileStrict accepted %s", tc.name)
			}
		})
	}
	p := filepath.Join(t.TempDir(), "strict-good.yaml")
	if err := os.WriteFile(p, []byte("max_retries: 3\nmax_retriez: 9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, dropped, err := LoadFileStrict(p)
	if err != nil || cfg.MaxRetries != 3 || len(dropped) != 1 || dropped[0] != "max_retriez" {
		t.Fatalf("strict good load = %+v dropped=%v err=%v", cfg.MaxRetries, dropped, err)
	}
}

// TestAllowedBaseURLDiagnosticRedactsSecrets pins the one owner of a rejected
// allowlist entry's diagnostic. The error reaches the process log and the
// /admin/reload response body, so an entry carrying userinfo must never echo
// its credential, and a query, fragment or path must not be reflected either.
func TestAllowedBaseURLDiagnosticRedactsSecrets(t *testing.T) {
	credential := "s3cr3t-userinfo"
	cases := []struct {
		name  string
		entry string
		leaks []string
	}{
		{"userinfo", "https://user:" + credential + "@api.example.com", []string{credential, "user:"}},
		{"userinfo with dead forms", "http://user:" + credential + "@api.example.com/v1?q=" + credential, []string{credential, "user:"}},
		{"query secret", "https://api.example.com?api_key=" + credential, []string{credential}},
		{"fragment secret", "https://api.example.com#fragment-" + credential, []string{credential}},
		{"uppercase scheme with secret path", "HTTPS://api.example.com/" + credential, []string{credential}},
		{"unparsable", "://" + credential, []string{credential}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			c := Default()
			c.AllowedBaseURLs = []string{test.entry}
			err := c.Validate()
			if err == nil {
				t.Fatalf("entry %q was accepted", test.entry)
			}
			for _, leak := range test.leaks {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("diagnostic leaks %q: %v", leak, err)
				}
			}
			if !strings.Contains(err.Error(), "allowed_base_urls") {
				t.Fatalf("diagnostic does not name the key: %v", err)
			}
		})
	}
	// A valid entry still loads, and its diagnostic path is unused.
	c := Default()
	c.AllowedBaseURLs = []string{"https://api.example.com"}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid entry rejected: %v", err)
	}
}
