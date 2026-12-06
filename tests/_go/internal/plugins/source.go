package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
)

type sourceRoundTrip func(*http.Request) (*http.Response, error)

func (f sourceRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func sourceResponse(body []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(string(body))),
		Header:     make(http.Header),
	}
}

func sourceRedirect(location string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusFound,
		Header:     http.Header{"Location": []string{location}},
		Body:       io.NopCloser(strings.NewReader("")),
	}
}

func TestParseGitHubRefRejectsUnsafeSources(t *testing.T) {
	bad := []string{
		"",
		" github:owner/repo@0.1.0",
		"github:owner/repo@main",
		"github:owner/repo",
		"github:owner/repo@",
		"github:../repo@0.1.0",
		"github:owner/repo@vv0.1.0",
		"github:owner/repo@01.2.3",
		"github:owner/repo@1.2.3+build",
		"github:owner/repo@18446744073709551616.0.0.0",
		"http://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin",
		"https://example.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin",
		"https://github.com:9999/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin",
		"https://user:pass@github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin",
		"https://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin#frag",
		"https://github.com/owner/repo/raw/main/plugin.mvplugin",
		"https://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin?x=1",
		"https://github.com/owner/repo/releases/download/v0.1.0/escape%2F..mvplugin",
		"https://github.com/owner/repo/releases/download/main/millivolt-fixture.mvplugin",
	}
	for _, ref := range bad {
		if _, err := parseGitHubRef(ref); err == nil {
			t.Errorf("accepted unsafe source %q", ref)
		}
	}
}

func TestParseGitHubRefAcceptsReleaseForms(t *testing.T) {
	short, err := parseGitHubRef("github:owner/repo@v0.1.0")
	if err != nil || short.owner != "owner" || short.repo != "repo" || short.tag != "v0.1.0" {
		t.Fatalf("short = %+v, %v", short, err)
	}
	latest, err := parseGitHubRef("github:owner/repo@latest")
	if err != nil || latest.tag != "latest" {
		t.Fatalf("latest = %+v, %v", latest, err)
	}
	direct, err := parseGitHubRef("https://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin")
	if err != nil || direct.assetURL == "" {
		t.Fatalf("direct = %+v, %v", direct, err)
	}
	// The canonical release grammar owns tag validation: an oversized
	// component is ordered exactly, never wrapped or refused by uint64 overflow.
	huge, err := parseGitHubRef("github:owner/repo@18446744073709551616.0.0")
	if err != nil || huge.tag != "18446744073709551616.0.0" {
		t.Fatalf("huge = %+v, %v", huge, err)
	}
}

func TestGitHubSourceFetch(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	archive := signedArchiveBytes(t, "fixture", "0.1.0", key, "release")
	assetURL := "https://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin"
	releaseJSON := []byte(`{"tag_name":"v0.1.0","assets":[{"name":"millivolt-fixture.mvplugin","state":"uploaded","browser_download_url":"` + assetURL + `"}]}`)
	calls := 0
	client := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Host == "api.github.com" {
			return sourceResponse(releaseJSON), nil
		}
		if req.URL.String() == assetURL {
			return sourceResponse(archive), nil
		}
		t.Fatalf("unexpected URL %q", req.URL)
		return nil, nil
	}))
	fetched, err := client.Fetch(context.Background(), "github:owner/repo@latest")
	if err != nil {
		t.Fatal(err)
	}
	// Source keeps the original tag spelling; ResolvedVersion is canonical.
	if calls != 2 || fetched.Source != "github:owner/repo@v0.1.0" || fetched.ResolvedVersion != "0.1.0" {
		t.Fatalf("fetch = %+v, calls=%d", fetched, calls)
	}
	if string(fetched.Raw) != string(archive) {
		t.Fatal("fetch changed archive bytes")
	}
}

func TestGitHubSourceAllowsSignedAssetRedirectQuery(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	archive := signedArchiveBytes(t, "fixture", "0.1.0", key, "release")
	assetURL := "https://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin"
	redirectURL := "https://release-assets.githubusercontent.com/asset?sig=abc"
	calls := 0
	client := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() == assetURL {
			return sourceRedirect(redirectURL), nil
		}
		if req.URL.String() == redirectURL {
			return sourceResponse(archive), nil
		}
		t.Fatalf("unexpected URL %q", req.URL)
		return nil, nil
	}))
	fetched, err := client.Fetch(context.Background(), assetURL)
	if err != nil || calls != 2 {
		t.Fatalf("fetch = %+v, calls=%d, err=%v", fetched, calls, err)
	}
	if string(fetched.Raw) != string(archive) {
		t.Fatal("redirect changed archive bytes")
	}
}

// TestGitHubSourceRedirectRejections covers every redirect refusal branch:
// non-allowlisted host, port-suffixed look-alikes (Host is matched with port
// on every hop, R1-36), scheme downgrade, userinfo, fragment, queries outside
// the asset CDNs, and the redirect budget.
func TestGitHubSourceRedirectRejections(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	archive := signedArchiveBytes(t, "fixture", "0.1.0", key, "release")
	assetURL := "https://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin"
	badRedirects := []string{
		"https://evil.example/asset",
		"https://github.com:9999/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin",
		"https://api.github.com:443/repos",
		"https://release-assets.githubusercontent.com:8443/asset?sig=abc",
		"http://release-assets.githubusercontent.com/asset",
		"https://user@release-assets.githubusercontent.com/asset",
		"https://release-assets.githubusercontent.com/asset#frag",
		"https://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin?sig=abc",
		"https://api.github.com/repos?x=1",
	}
	for _, redirect := range badRedirects {
		client := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == assetURL {
				return sourceRedirect(redirect), nil
			}
			t.Errorf("redirect to %q was followed", req.URL)
			return sourceResponse(archive), nil
		}))
		if _, err := client.Fetch(context.Background(), assetURL); err == nil {
			t.Errorf("redirect %q accepted", redirect)
		}
	}

	// More than sourceMaxRedirects hops: the budget refuses even when every
	// hop is an allowlisted CDN URL.
	hops := 0
	client := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
		hops++
		return sourceRedirect(fmt.Sprintf("https://release-assets.githubusercontent.com/hop%d?sig=abc", hops)), nil
	}))
	if _, err := client.Fetch(context.Background(), assetURL); err == nil ||
		!strings.Contains(err.Error(), "redirect") {
		t.Fatalf("redirect budget not enforced: %v", err)
	}
	if hops > sourceMaxRedirects+1 {
		t.Fatalf("followed %d hops, want at most %d", hops, sourceMaxRedirects+1)
	}
}

// TestGitHubSourceTransportFailureIsStatic pins the refusal class of a client
// failure: net/http overwrites a *url.Error's URL with the remote-chosen
// Location header after CheckRedirect refuses a hop and quotes an unparsable
// Location into the text, so no byte the remote sent may reach the error. A
// redirect refusal is the policy's own static text; a transport failure names
// only the validated request URL and one static cause class chosen by a type
// predicate. Every typed row carries the marker ATTACKER in the field an
// operator-facing message would be tempted to quote. The refused and
// canceled rows carry none: their causes print only fixed local text
// ("connection refused", "context canceled"), so a quote of those causes is
// invisible to this test. A class replaces its
// cause, so only the timeout class answers a typed predicate: errors.Is for
// the context sentinel, and for the net deadline on a dial timeout.
func TestGitHubSourceTransportFailureIsStatic(t *testing.T) {
	assetURL := "https://github.com/owner/repo/releases/download/0.1.0/millivolt-fixture.mvplugin"
	longLocation := "https://github.com/" + strings.Repeat("a", 3000)
	dnsFailure := &net.OpError{Op: "dial", Err: &net.DNSError{Err: "ATTACKER", Name: "ATTACKER"}}
	// The marker sits where Error() prints it (the detail of an invalid
	// certificate), not only in the unverified chain, which the text never
	// names.
	tlsFailure := &net.OpError{Op: "remote error", Err: &tls.CertificateVerificationError{
		Err:                    x509.CertificateInvalidError{Reason: x509.Expired, Detail: "ATTACKER"},
		UnverifiedCertificates: []*x509.Certificate{{Raw: []byte("ATTACKER")}},
	}}
	for _, tc := range []struct {
		name       string
		location   string
		transport  error
		wantText   string
		wantReqURL bool
		keeps      func(error) bool
	}{
		{name: "userinfo", location: "https://user:secret-value@github.com/x", wantText: "plugin source redirect is not allowed"},
		{name: "unparsable", location: "https://github.com/%zz", wantText: "plugin source transport failed", wantReqURL: true},
		{name: "long", location: longLocation, wantText: "too many plugin source redirects"},
		{
			name: "timeout", transport: context.DeadlineExceeded,
			wantText: "context deadline exceeded: plugin source transport timed out", wantReqURL: true,
			keeps: func(err error) bool { return errors.Is(err, context.DeadlineExceeded) },
		},
		{
			name: "dial_timeout", transport: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded},
			wantText: "context deadline exceeded: plugin source transport timed out", wantReqURL: true,
			keeps: func(err error) bool {
				return errors.Is(err, context.DeadlineExceeded) && errors.Is(err, os.ErrDeadlineExceeded)
			},
		},
		{
			name: "dns", transport: dnsFailure,
			wantText: "plugin source host did not resolve", wantReqURL: true,
		},
		{
			name: "tls", transport: tlsFailure,
			wantText: "plugin source certificate is not trusted", wantReqURL: true,
		},
		// The three x509 types isTLSFailure names. UnknownAuthorityError prints
		// fixed local text; HostnameError prints its Host and
		// CertificateInvalidError prints its Detail, so those two rows carry
		// the remote marker where their Error() prints it. They are the
		// strongest rows that exist for these types; keep the markers.
		{
			name: "tls_unknown_authority", transport: x509.UnknownAuthorityError{},
			wantText: "plugin source certificate is not trusted", wantReqURL: true,
		},
		{
			// HostnameError.Error() dereferences Certificate.
			name: "tls_hostname", transport: x509.HostnameError{Host: "ATTACKER", Certificate: &x509.Certificate{}},
			wantText: "plugin source certificate is not trusted", wantReqURL: true,
		},
		{
			name: "tls_invalid", transport: x509.CertificateInvalidError{Reason: x509.Expired, Detail: "ATTACKER"},
			wantText: "plugin source certificate is not trusted", wantReqURL: true,
		},
		{
			name: "refused", transport: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED},
			wantText: "plugin source connection was refused", wantReqURL: true,
		},
		{
			name: "canceled", transport: context.Canceled,
			wantText: "plugin source request was canceled", wantReqURL: true,
		},
		{name: "other", transport: errors.New("ATTACKER"), wantText: "plugin source transport failed", wantReqURL: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
				if tc.transport != nil {
					return nil, tc.transport
				}
				return sourceRedirect(tc.location), nil
			}))
			_, err := source.Fetch(context.Background(), assetURL)
			if err == nil {
				t.Fatal("fetch accepted a refused transport")
			}
			for _, remote := range []string{"secret-value", "user:", "%zz", "ATTACKER", strings.Repeat("a", 100)} {
				if strings.Contains(err.Error(), remote) {
					t.Errorf("error text carries remote-chosen bytes %q: %v", remote, err)
				}
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("error = %q, want the static class %q", err, tc.wantText)
			}
			if got := strings.Contains(err.Error(), assetURL); got != tc.wantReqURL {
				t.Errorf("error = %q, names the request URL = %v, want %v", err, got, tc.wantReqURL)
			}
			if tc.keeps != nil && !tc.keeps(err) {
				t.Errorf("error %v does not keep the typed cause of its class", err)
			}
		})
	}
}

// TestGitHubSourceInitialURLPolicy pins the initial-URL gate: Host is matched
// with port exactly like the redirect policy, and query/fragment/userinfo are
// refused before any request.
func TestGitHubSourceInitialURLPolicy(t *testing.T) {
	client := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
		t.Errorf("disallowed initial URL reached the transport: %q", req.URL)
		return sourceResponse(nil), nil
	}))
	bad := []string{
		"https://github.com:9999/owner/repo/releases/download/v0.1.0/x.mvplugin",
		"https://api.github.com:443/repos/owner/repo/releases/latest",
		"https://evil.example/asset",
		"http://api.github.com/repos",
		"https://user@api.github.com/repos",
		"https://api.github.com/repos?x=1",
		"https://api.github.com/repos#frag",
	}
	for _, rawURL := range bad {
		if _, err := client.fetchBytes(context.Background(), rawURL, 1024); err == nil {
			t.Errorf("initial URL %q accepted", rawURL)
		}
	}
}

func TestGitHubSourceReleaseDocumentFailures(t *testing.T) {
	assetURL := "https://github.com/owner/repo/releases/download/v0.1.0/millivolt-fixture.mvplugin"
	docs := []struct {
		name string
		body string
		want string
	}{
		{"no asset", `{"tag_name":"v0.1.0","assets":[]}`, "no .mvplugin asset"},
		{"non-semver tag", `{"tag_name":"nightly","assets":[{"name":"millivolt-fixture.mvplugin","state":"uploaded","browser_download_url":"` + assetURL + `"}]}`, "semantic version"},
		{"non-uploaded state", `{"tag_name":"v0.1.0","assets":[{"name":"millivolt-fixture.mvplugin","state":"starter","browser_download_url":"` + assetURL + `"}]}`, "no .mvplugin asset"},
		{"asset url with query", `{"tag_name":"v0.1.0","assets":[{"name":"millivolt-fixture.mvplugin","state":"uploaded","browser_download_url":"` + assetURL + `?x=1"}]}`, "no .mvplugin asset"},
		{"asset url off host", `{"tag_name":"v0.1.0","assets":[{"name":"millivolt-fixture.mvplugin","state":"uploaded","browser_download_url":"https://evil.example/x.mvplugin"}]}`, "no .mvplugin asset"},
		{"invalid json", `{"tag_name":`, "invalid GitHub release document"},
	}
	for _, doc := range docs {
		client := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
			return sourceResponse([]byte(doc.body)), nil
		}))
		_, err := client.Fetch(context.Background(), "github:owner/repo@latest")
		if err == nil || !strings.Contains(err.Error(), doc.want) {
			t.Errorf("%s: err = %v, want %q", doc.name, err, doc.want)
		}
	}

	// Oversized release document: the 256 KiB cap refuses before decode.
	oversized := `{"tag_name":"v0.1.0","padding":"` + strings.Repeat("x", sourceMaxReleaseJSON) + `"}`
	client := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
		return sourceResponse([]byte(oversized)), nil
	}))
	if _, err := client.Fetch(context.Background(), "github:owner/repo@latest"); err == nil ||
		!strings.Contains(err.Error(), "cap") {
		t.Fatalf("oversized release document accepted: %v", err)
	}

	// Oversized archive: the package cap refuses the asset body.
	client = NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "api.github.com" {
			return sourceResponse([]byte(`{"tag_name":"v0.1.0","assets":[{"name":"millivolt-fixture.mvplugin","state":"uploaded","browser_download_url":"` + assetURL + `"}]}`)), nil
		}
		return sourceResponse(make([]byte, MaxPackageArchiveBytes+1)), nil
	}))
	if _, err := client.Fetch(context.Background(), "github:owner/repo@latest"); err == nil ||
		!strings.Contains(err.Error(), "cap") {
		t.Fatalf("oversized archive accepted: %v", err)
	}

	// Non-200 source answer.
	client = NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	}))
	if _, err := client.Fetch(context.Background(), "github:owner/repo@latest"); err == nil ||
		!strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("non-200 answer accepted: %v", err)
	}
}

func TestLatestSourceRoundTrip(t *testing.T) {
	latest, err := latestSource("github:owner/repo@v0.1.0")
	if err != nil || latest != "github:owner/repo@latest" {
		t.Fatalf("latest = %q, %v", latest, err)
	}
	if _, err := latestSource("local"); err == nil {
		t.Fatal("local source resolved as a GitHub line")
	}
}
