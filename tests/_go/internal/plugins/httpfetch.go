package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
	"github.com/LLM-4-People/millivolt/internal/plugincred"
)

// dummySecret is a fixture value, never a real credential. It exists to
// prove the leak channels stay closed: it must never appear in a guest
// error string or a host log line.
const dummySecret = "not-a-real-secret-0123456789"

func fetchRequestJSON(t *testing.T, req httpFetchRequest) []byte {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func intPtr(v int) *int { return &v }

// TestNormalizeHTTPHostsSharesConfigGrammar pins the runtime allowlist
// normalization to the one config canonicalizer the loader validates through
// (L1). A canonical entry keys its exact lowercase host[:port] image; a dead
// or non-canonical spelling the loader refuses (wildcard, out-of-band port,
// uppercase, surrounding whitespace) is dropped, never folded into the set.
// Before the shared owner, normalizeHTTPHosts lowercased and trimmed every
// non-empty string, so a wildcard or a :0 port silently widened the boundary.
func TestNormalizeHTTPHostsSharesConfigGrammar(t *testing.T) {
	got := normalizeHTTPHosts([]string{
		"plugins.example.invalid",
		"plugins.example.invalid:8443",
		"[2001:db8::1]:443",
		"PLUGINS.example.invalid",
		" plugins.example.invalid ",
		"*.example.invalid",
		"plugins.example.invalid:0",
		"plugins.example.invalid:65536",
		"",
	})
	want := map[string]struct{}{
		"plugins.example.invalid":      {},
		"plugins.example.invalid:8443": {},
		"[2001:db8::1]:443":            {},
	}
	if len(got) != len(want) {
		t.Fatalf("normalizeHTTPHosts kept %d entries, want %d: %#v", len(got), len(want), got)
	}
	for host := range want {
		if _, ok := got[host]; !ok {
			t.Fatalf("normalizeHTTPHosts dropped canonical host %q: %#v", host, got)
		}
	}
}

func TestFetchHTTPEnforcesAllowlistAndBodyCap(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"percent":62}`))
	})
	raw := fetchRequestJSON(t, httpFetchRequest{
		URL:              server.URL + "/api/usage/limits",
		Method:           "GET",
		MaxResponseBytes: intPtr(32 << 10),
	})
	got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, nil, client)
	if got.Status != http.StatusOK || got.Body != `{"percent":62}` || got.Error != "" {
		t.Fatalf("allowed fetch = %+v", got)
	}
	denied := fetchHTTPWithEnv(context.Background(), raw, map[string]struct{}{}, os.LookupEnv, nil, client)
	if denied.Status != 0 || denied.Error != "fetch host is not allowlisted" {
		t.Fatalf("denied fetch = %+v", denied)
	}
	badMethod := fetchHTTPWithEnv(context.Background(),
		fetchRequestJSON(t, httpFetchRequest{URL: server.URL, Method: "POST"}), allowed, os.LookupEnv, nil, client)
	if badMethod.Error != "fetch method must be GET" {
		t.Fatalf("non-GET fetch = %+v", badMethod)
	}
}

// TestFetchHTTPRequiresHTTPS is the R1-19 scheme regression: plaintext HTTP
// is refused outright even when the host is allowlisted, so a request
// credential can never travel in cleartext.
func TestFetchHTTPRequiresHTTPS(t *testing.T) {
	for _, rawURL := range []string{
		"http://plugins.example.test/usage",
		"http://127.0.0.1:8080/usage",
		"ftp://plugins.example.test/usage",
		"https://user:pass@plugins.example.test/usage",
		"https:///missing-host",
	} {
		got := fetchHTTPWithEnv(context.Background(),
			fetchRequestJSON(t, httpFetchRequest{URL: rawURL}),
			map[string]struct{}{"plugins.example.test": {}, "127.0.0.1:8080": {}},
			os.LookupEnv, nil, nil)
		if got.Error != "fetch URL must use https" {
			t.Fatalf("URL %q = %+v, want the https refusal", rawURL, got)
		}
	}
}

// TestFetchEnvExpansionRefusesNonCredentialNames is the R1-3 regression:
// ${env:NAME} expands only the operator-declared credential family. Every
// other name, including the operator token, is refused before any lookup,
// and the refusal never carries a value.
func TestFetchEnvExpansionRefusesNonCredentialNames(t *testing.T) {
	t.Setenv("DUMMY_SECRET", dummySecret)
	t.Setenv("MILLIVOLT_OPERATOR_TOKEN", dummySecret)
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_CONSOLE", "fixture-credential-value")
	var lookedUp []string
	lookup := func(name string) (string, bool) {
		lookedUp = append(lookedUp, name)
		return os.LookupEnv(name)
	}
	for _, name := range []string{
		"DUMMY_SECRET",
		"MILLIVOLT_OPERATOR_TOKEN",
		"PATH",
		"MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_",
		"MILLIVOLT_PLUGIN_HTTP_CREDENTIAL__LEADING",
		"OTHER_PREFIX_CONSOLE",
	} {
		lookedUp = nil
		raw := fetchRequestJSON(t, httpFetchRequest{
			URL: "https://plugins.example.test/${env:" + name + "}",
		})
		got := fetchHTTPWithEnv(context.Background(), raw,
			map[string]struct{}{"plugins.example.test": {}}, lookup, nil, nil)
		if got.Error != "fetch URL environment is unavailable" {
			t.Fatalf("env name %q = %+v, want the generic refusal", name, got)
		}
		if strings.Contains(got.Error, dummySecret) {
			t.Fatalf("env name %q leaked the dummy secret into the guest error", name)
		}
		for _, consulted := range lookedUp {
			if consulted == name {
				t.Fatalf("env name %q was looked up before the family gate refused it", name)
			}
		}
	}
}

// TestFetchEnvCredentialFamilySuccessPath is the intended mechanism: an
// allowlisted loopback server receives the credential value only through the
// operator-provisioned credential family expansion, and the guest error
// channel stays clean.
func TestFetchEnvCredentialFamilySuccessPath(t *testing.T) {
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_CONSOLE", "fixture-credential-value")
	var observedPath string
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		observedPath = r.URL.Path
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	raw := fetchRequestJSON(t, httpFetchRequest{
		URL: server.URL + "/usage/${env:MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_CONSOLE}/limits",
	})
	got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, nil, client)
	if got.Error != "" || got.Status != http.StatusOK {
		t.Fatalf("credentialed fetch = %+v", got)
	}
	if observedPath != "/usage/fixture-credential-value/limits" {
		t.Fatalf("server saw path %q, want the expanded credential family value", observedPath)
	}
}

// TestFetchTransportErrorNeverEchoesURL is the R1-3 error-echo regression:
// the PR returned url.Error text quoting the full expanded URL into guest
// memory. The guest now receives a static transport class, and the host log
// line names only the allowlisted host and the class. The transport failure
// is a deterministic TLS verification refusal against the loopback fixture.
func TestFetchTransportErrorNeverEchoesURL(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_LEAK", dummySecret)
	server, allowed, _ := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("the failing transport reached the server")
	})
	// A client without the fixture's certificate authority fails the TLS
	// handshake; url.Error quotes the full expanded URL in its message.
	untrusting := &http.Client{Transport: &http.Transport{}}
	raw := fetchRequestJSON(t, httpFetchRequest{
		URL: server.URL + "/${env:MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_LEAK}",
	})
	got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, nil, untrusting)
	if got.Error != "fetch transport failed" {
		t.Fatalf("transport error = %+v, want the generic class", got)
	}
	if strings.Contains(got.Error, dummySecret) {
		t.Fatal("the expanded URL's credential value leaked into the guest error")
	}
	if strings.Contains(got.Error, "127.0.0.1") || strings.Contains(got.Error, "Get ") {
		t.Fatalf("guest error carries URL material: %q", got.Error)
	}
	if strings.Contains(logs.String(), dummySecret) {
		t.Fatal("the host log line leaked the expanded URL's credential value")
	}
	if !strings.Contains(logs.String(), "fetch transport failed") || !strings.Contains(logs.String(), "127.0.0.1:") {
		t.Fatalf("host log line must name the allowlisted host and class: %q", logs.String())
	}
}

// TestFetchTimeoutErrorIsGeneric proves the deadline class also never quotes
// the URL: a slow allowlisted server times out into the static class.
func TestFetchTimeoutErrorIsGeneric(t *testing.T) {
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_LEAK", dummySecret)
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	})
	raw := fetchRequestJSON(t, httpFetchRequest{
		URL:       server.URL + "/${env:MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_LEAK}",
		TimeoutMs: intPtr(50),
	})
	got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, nil, client)
	if got.Error != "fetch timed out" {
		t.Fatalf("timeout = %+v, want the generic class", got)
	}
	if strings.Contains(got.Error, dummySecret) {
		t.Fatal("timeout error leaked the credential value")
	}
}

// TestFetchParamRejection is the R1-32 regression: explicit out-of-range
// timeout_ms and max_response_bytes values are denied, never clamped, while
// omitted parameters keep the host defaults and the boundary values pass.
func TestFetchParamRejection(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	for _, tc := range []struct {
		name string
		req  httpFetchRequest
		want string
		// tolerateTimeout marks the 1ms floor case: its point is that the
		// value is ACCEPTED (never "out of range"), not that a 1ms
		// wall-clock round trip always wins under parallel suite load.
		tolerateTimeout bool
	}{
		{"zero timeout", httpFetchRequest{URL: server.URL, TimeoutMs: intPtr(0)}, "fetch timeout out of range", false},
		{"negative timeout", httpFetchRequest{URL: server.URL, TimeoutMs: intPtr(-1)}, "fetch timeout out of range", false},
		{"oversized timeout", httpFetchRequest{URL: server.URL, TimeoutMs: intPtr(5001)}, "fetch timeout out of range", false},
		{"zero response cap", httpFetchRequest{URL: server.URL, MaxResponseBytes: intPtr(0)}, "fetch response cap out of range", false},
		{"negative response cap", httpFetchRequest{URL: server.URL, MaxResponseBytes: intPtr(-5)}, "fetch response cap out of range", false},
		{"oversized response cap", httpFetchRequest{URL: server.URL, MaxResponseBytes: intPtr(maxFetchResponseBytes + 1)}, "fetch response cap out of range", false},
		{"timeout at the cap", httpFetchRequest{URL: server.URL, TimeoutMs: intPtr(5000)}, "", false},
		{"timeout at the floor", httpFetchRequest{URL: server.URL, TimeoutMs: intPtr(1)}, "", true},
		{"response cap at the cap", httpFetchRequest{URL: server.URL, MaxResponseBytes: intPtr(maxFetchResponseBytes)}, "", false},
		{"response cap at the floor", httpFetchRequest{URL: server.URL, MaxResponseBytes: intPtr(1)}, "fetch body exceeds host cap", false},
		{"defaults when omitted", httpFetchRequest{URL: server.URL}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fetchHTTPWithEnv(context.Background(), fetchRequestJSON(t, tc.req), allowed, os.LookupEnv, nil, client)
			if got.Error != tc.want && !(tc.tolerateTimeout && got.Error == "fetch timed out") {
				t.Fatalf("fetch = %+v, want error %q", got, tc.want)
			}
			if tc.want == "" && got.Error == "" && got.Status != http.StatusOK {
				t.Fatalf("in-range fetch = %+v, want 200", got)
			}
		})
	}
}

// TestFetchRequestBodyCap proves the response cap is enforced against the
// real body, with the status preserved and a static error class.
func TestFetchRequestBodyCap(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 2048)))
	})
	raw := fetchRequestJSON(t, httpFetchRequest{URL: server.URL, MaxResponseBytes: intPtr(1024)})
	got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, nil, client)
	if got.Status != http.StatusOK || got.Error != "fetch body exceeds host cap" || got.Body != "" {
		t.Fatalf("oversized body = %+v", got)
	}
}

// TestFetchRequestCredentialHostBinding is the R1-19 cross-host refusal
// table: the tracked request's provider credential attaches only to the
// exact provider host[:port] it was minted for.
func TestFetchRequestCredentialHostBinding(t *testing.T) {
	var observedAuth string
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		observedAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	host := strings.TrimPrefix(server.URL, "https://")
	raw := fetchRequestJSON(t, httpFetchRequest{URL: server.URL + "/usage", CredentialID: requestCredentialID})
	for _, tc := range []struct {
		name       string
		cred       *plugincred.Credential
		wantError  string
		wantAttach bool
	}{
		{"own host", &plugincred.Credential{Header: "Authorization", Value: "Bearer fixture-request-value", Host: host}, "", true},
		{"host case insensitive", &plugincred.Credential{Header: "Authorization", Value: "Bearer fixture-request-value", Host: strings.ToUpper(host)}, "", true},
		{"cross host", &plugincred.Credential{Header: "Authorization", Value: "Bearer fixture-request-value", Host: "other.example.test"}, "request credential host mismatch", false},
		{"port mismatch", &plugincred.Credential{Header: "Authorization", Value: "Bearer fixture-request-value", Host: host + ":443"}, "request credential host mismatch", false},
		{"empty host", &plugincred.Credential{Header: "Authorization", Value: "Bearer fixture-request-value"}, "request credential host mismatch", false},
		{"no credential", nil, "request credential unavailable", false},
		{"empty value", &plugincred.Credential{Header: "Authorization", Host: host}, "request credential unavailable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observedAuth = ""
			got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, tc.cred, client)
			if got.Error != tc.wantError {
				t.Fatalf("fetch = %+v, want error %q", got, tc.wantError)
			}
			if tc.wantAttach {
				if got.Status != http.StatusOK || observedAuth != "Bearer fixture-request-value" {
					t.Fatalf("credential did not attach on its own host: %+v auth=%q", got, observedAuth)
				}
			} else if observedAuth != "" {
				t.Fatal("credential reached the server despite the refusal")
			}
		})
	}
}

func TestFetchRequestCredentialHeaderMismatch(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("header-mismatched credential reached the server")
	})
	host := strings.TrimPrefix(server.URL, "https://")
	raw := fetchRequestJSON(t, httpFetchRequest{
		URL: server.URL, CredentialID: requestCredentialID, CredentialHeader: "X-Other",
	})
	cred := &plugincred.Credential{Header: "Authorization", Value: "Bearer fixture-request-value", Host: host}
	got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, cred, client)
	if got.Error != "fetch credential header mismatch" {
		t.Fatalf("fetch = %+v, want the header mismatch refusal", got)
	}
}

func TestFetchEnvCredentialIDLookup(t *testing.T) {
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_CONSOLE", "fixture-console-value")
	var observedCookie string
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		observedCookie = r.Header.Get("Cookie")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	raw := fetchRequestJSON(t, httpFetchRequest{
		URL: server.URL, CredentialID: "console", CredentialHeader: "Cookie",
	})
	got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, nil, client)
	if got.Error != "" || observedCookie != "fixture-console-value" {
		t.Fatalf("env credential fetch = %+v cookie=%q", got, observedCookie)
	}
	for _, tc := range []struct {
		name string
		req  httpFetchRequest
		want string
	}{
		{"invalid id", httpFetchRequest{URL: server.URL, CredentialID: "Bad Id", CredentialHeader: "Cookie"}, "invalid fetch credential id"},
		{"missing header", httpFetchRequest{URL: server.URL, CredentialID: "console"}, "invalid fetch credential header"},
		{"header with colon", httpFetchRequest{URL: server.URL, CredentialID: "console", CredentialHeader: "X:Y"}, "invalid fetch credential header"},
		{"missing env", httpFetchRequest{URL: server.URL, CredentialID: "absent", CredentialHeader: "Cookie"}, "fetch credential unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fetchHTTPWithEnv(context.Background(), fetchRequestJSON(t, tc.req), allowed, os.LookupEnv, nil, client)
			if got.Error != tc.want {
				t.Fatalf("fetch = %+v, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchEnvCredentialValueGuards(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("a guarded credential value reached the server")
	})
	for _, value := range []string{
		"line\r\nbreak",
		"line\nbreak",
		strings.Repeat("x", maxFetchCredential+1),
	} {
		lookup := func(name string) (string, bool) {
			if name == "MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_GUARDED" {
				return value, true
			}
			return "", false
		}
		raw := fetchRequestJSON(t, httpFetchRequest{
			URL: server.URL, CredentialID: "guarded", CredentialHeader: "Cookie",
		})
		got := fetchHTTPWithEnv(context.Background(), raw, allowed, lookup, nil, client)
		if got.Error != "fetch credential unavailable" {
			t.Fatalf("guarded value = %+v, want the refusal", got)
		}
	}
}

// TestFetchCredentialFieldBounds pins the schema-declared credential field
// caps at the real host boundary (A4): the mock enforced 64/128 as raw
// literals while the host accepted an over-long credential_header, so a guest
// could pass the mock and differ at the real boundary. The caps below are the
// schema limits values; the ABI parity gate pins the host constants to them.
func TestFetchCredentialFieldBounds(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	host := strings.TrimPrefix(server.URL, "https://")
	lookup := func(name string) (string, bool) {
		return "fixture-credential-value", strings.HasPrefix(name, credentialEnvPrefix)
	}
	for _, tc := range []struct {
		name string
		req  httpFetchRequest
		cred *plugincred.Credential
		want string
	}{
		{"env header over cap", httpFetchRequest{URL: server.URL, CredentialID: "console", CredentialHeader: strings.Repeat("H", 129)}, nil, "invalid fetch credential header"},
		{"env header at cap", httpFetchRequest{URL: server.URL, CredentialID: "console", CredentialHeader: strings.Repeat("H", 128)}, nil, ""},
		{"env id over cap", httpFetchRequest{URL: server.URL, CredentialID: strings.Repeat("a", 65), CredentialHeader: "Cookie"}, nil, "invalid fetch credential id"},
		{"env id at cap", httpFetchRequest{URL: server.URL, CredentialID: strings.Repeat("a", 64), CredentialHeader: "Cookie"}, nil, ""},
		// The request arm caps the guest-supplied header name too, even when
		// it matches the provider's own (operator-configured) header: the
		// guest may still omit credential_header and receive the credential.
		{"request header over cap", httpFetchRequest{URL: server.URL, CredentialID: requestCredentialID, CredentialHeader: strings.Repeat("H", 129)},
			&plugincred.Credential{Header: strings.Repeat("H", 129), Value: "Bearer fixture-request-value", Host: host}, "invalid fetch credential header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fetchHTTPWithEnv(context.Background(), fetchRequestJSON(t, tc.req), allowed, lookup, tc.cred, client)
			if got.Error != tc.want {
				t.Fatalf("fetch = %+v, want error %q", got, tc.want)
			}
			if tc.want == "" && got.Status != http.StatusOK {
				t.Fatalf("at-cap credential field refused: %+v", got)
			}
		})
	}
}

func TestFetchHeaderGuards(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("a malformed header reached the server")
	})
	manyHeaders := map[string]string{}
	for i := 0; i <= maxFetchHeaderEntries; i++ {
		manyHeaders[fmt.Sprintf("X-Fixture-%02d", i)] = "v"
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{"crlf value", map[string]string{"X-Fixture": "a\r\nb"}, "invalid fetch header"},
		{"newline value", map[string]string{"X-Fixture": "a\nb"}, "invalid fetch header"},
		{"colon name", map[string]string{"X:Fixture": "v"}, "invalid fetch header"},
		{"empty name", map[string]string{"": "v"}, "invalid fetch header"},
		{"too many entries", manyHeaders, "fetch headers exceed host bounds"},
		{"oversized value", map[string]string{"X-Fixture": strings.Repeat("v", maxFetchHeaderBytes+1)}, "fetch headers exceed host bounds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fetchRequestJSON(t, httpFetchRequest{URL: server.URL, Headers: tc.headers})
			got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, nil, client)
			if got.Error != tc.want {
				t.Fatalf("fetch = %+v, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchRedirectNotFollowed(t *testing.T) {
	var redirected bool
	target, _, _ := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		redirected = true
		_, _ = w.Write([]byte(`{}`))
	})
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusFound)
	})
	raw := fetchRequestJSON(t, httpFetchRequest{URL: server.URL + "/start"})
	got := fetchHTTPWithEnv(context.Background(), raw, allowed, os.LookupEnv, nil, client)
	if got.Status != http.StatusFound {
		t.Fatalf("redirect fetch = %+v, want the 302 returned without following", got)
	}
	if redirected {
		t.Fatal("the plugin client followed a redirect past the allowlist decision")
	}
}

func TestFetchRequestBoundsAndStrictDecode(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
		want string
	}{
		{"empty", nil, "fetch request exceeds host bounds"},
		{"oversized", []byte(`{"url":"https://example.test/` + strings.Repeat("x", maxFetchRequestBytes) + `"}`), "fetch request exceeds host bounds"},
		{"malformed", []byte(`{"url":`), "invalid fetch request"},
		{"unknown field", []byte(`{"url":"https://example.test","extra":1}`), "invalid fetch request"},
		{"duplicate key", []byte(`{"url":"https://example.test","url":"https://other.test"}`), "invalid fetch request"},
		{"empty url", []byte(`{"url":""}`), "invalid fetch URL"},
		{"oversized url", []byte(`{"url":"https://example.test/` + strings.Repeat("x", maxFetchURLBytes) + `"}`), "invalid fetch URL"},
		{"timeout string", []byte(`{"url":"https://example.test","timeout_ms":"5"}`), "invalid fetch request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fetchHTTPWithEnv(context.Background(), tc.raw, map[string]struct{}{"example.test": {}}, os.LookupEnv, nil, nil)
			if got.Error != tc.want {
				t.Fatalf("fetch = %+v, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchEnvValueGuards(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("a guarded env value reached the server")
	})
	for _, value := range []string{"", "has space", "has\ttab", "has\rreturn", "has\nline", "has/slash"} {
		lookup := func(name string) (string, bool) {
			return value, true
		}
		raw := fetchRequestJSON(t, httpFetchRequest{
			URL: server.URL + "/${env:MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_GUARDED}",
		})
		got := fetchHTTPWithEnv(context.Background(), raw, allowed, lookup, nil, client)
		if got.Error != "fetch URL environment is unavailable" {
			t.Fatalf("env value %q = %+v, want the refusal", value, got)
		}
	}
}

func TestCredentialEnvNameMapping(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want string
		ok   bool
	}{
		{"console", credentialEnvPrefix + "CONSOLE", true},
		{"my-credential.v2", credentialEnvPrefix + "MY_CREDENTIAL_V2", true},
		{"a", credentialEnvPrefix + "A", true},
		// A digit-leading id is valid: the placeholder's leading [A-Z] matches
		// the prefix's M, not the id image, so no inert-literal bypass exists.
		{"1abc", credentialEnvPrefix + "1ABC", true},
		{"", "", false},
		{"Upper", "", false},
		{"-leading", "", false},
		{strings.Repeat("a", 65), "", false},
	} {
		got, ok := credentialEnvName(tc.id)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("credentialEnvName(%q) = %q, %v, want %q, %v", tc.id, got, ok, tc.want, tc.ok)
		}
		if ok && !isCredentialEnvName(got) {
			t.Fatalf("the family gate refuses its own mapping %q", got)
		}
	}
	for _, name := range []string{
		"DUMMY_SECRET",
		"MILLIVOLT_OPERATOR_TOKEN",
		credentialEnvPrefix,
		credentialEnvPrefix + "BAD.NAME",
		credentialEnvPrefix + "_LEADING",
		credentialEnvPrefix + strings.Repeat("A", 65),
		"X" + credentialEnvPrefix + "CONSOLE",
	} {
		if isCredentialEnvName(name) {
			t.Fatalf("family gate accepted %q", name)
		}
	}
}

// TestFetchCredentialGrammarArmsAgree is the R2-C15 regression: the URL
// placeholder and the credential_id field are two arms of one grammar, so
// every id the credential_id arm accepts must have a reachable placeholder.
// The placeholder bound once capped the FULL env name at the id cap alone,
// stranding ids of 32-64 chars (env names 65-97) that the credential_id arm
// accepted. The boundary rows run both arms, the separator rows pin the
// many-to-one normalization, and the quantifier rows tie the bound to
// len(prefix)+maxID so the derivation cannot drift again.
func TestFetchCredentialGrammarArmsAgree(t *testing.T) {
	server, allowed, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	lookup := func(name string) (string, bool) {
		return "fixture-credential-value", strings.HasPrefix(name, credentialEnvPrefix)
	}
	for _, id := range []string{
		strings.Repeat("a", 31),                        // env name 64: the old full-name cap
		strings.Repeat("a", 32),                        // env name 65: stranded before the fix
		strings.Repeat("a", maxFetchCredentialIDBytes), // env name 97: the id cap
		"1abc",                          // digit-leading: the prefix's M satisfies the leading [A-Z]
		"foo-bar", "foo_bar", "foo.bar", // one env name, three spellings
	} {
		t.Run(id, func(t *testing.T) {
			envName, ok := credentialEnvName(id)
			if !ok {
				t.Fatalf("credentialEnvName(%q) refused a valid id", id)
			}
			// credential_id arm: the id reaches the lookup and attaches.
			got := fetchHTTPWithEnv(context.Background(), fetchRequestJSON(t, httpFetchRequest{
				URL: server.URL, CredentialID: id, CredentialHeader: "Cookie",
			}), allowed, lookup, nil, client)
			if got.Error != "" || got.Status != http.StatusOK {
				t.Fatalf("credential_id arm refused %q: %+v", id, got)
			}
			// URL placeholder arm: the same env name matches and expands.
			raw := "https://plugins.example.test/${env:" + envName + "}"
			expanded, err := expandFetchURL(raw, lookup)
			if err != nil {
				t.Fatalf("placeholder arm refused %q: %v", envName, err)
			}
			if expanded != "https://plugins.example.test/fixture-credential-value" {
				t.Fatalf("placeholder for %q did not expand: %q", id, expanded)
			}
		})
	}
	// Separator normalization is many-to-one: one env name, three spellings.
	for _, id := range []string{"foo-bar", "foo_bar", "foo.bar"} {
		name, ok := credentialEnvName(id)
		if !ok || name != credentialEnvPrefix+"FOO_BAR" {
			t.Fatalf("credentialEnvName(%q) = %q, %v, want the one normalized name", id, name, ok)
		}
	}
	// The quantifier derives from len(prefix)+maxID: the longest reachable
	// env name matches, one byte longer does not.
	longest := credentialEnvPrefix + strings.Repeat("A", maxFetchCredentialIDBytes)
	if !fetchEnvPlaceholder.MatchString("${env:" + longest + "}") {
		t.Fatalf("placeholder refuses the longest family name (%d bytes)", len(longest))
	}
	tooLong := credentialEnvPrefix + strings.Repeat("A", maxFetchCredentialIDBytes+1)
	if fetchEnvPlaceholder.MatchString("${env:" + tooLong + "}") {
		t.Fatalf("placeholder accepts a name beyond len(prefix)+maxID (%d bytes)", len(tooLong))
	}
}
