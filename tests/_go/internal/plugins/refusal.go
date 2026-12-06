package plugins

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefusalErrorPreservesPrimaryCause(t *testing.T) {
	cause := errors.New("primary refusal")
	refusal := NewRefusal(cause)
	if refusal == nil || refusal.Error() != cause.Error() {
		t.Fatalf("NewRefusal(%v) = %v", cause, refusal)
	}
	if errors.Unwrap(refusal) != cause {
		t.Fatalf("Unwrap = %v, want primary cause %v", errors.Unwrap(refusal), cause)
	}
	wrapped := fmt.Errorf("plugin mutation: %w", refusal)
	if !errors.Is(wrapped, cause) {
		t.Fatal("errors.Is lost the primary cause through the refusal wrapper")
	}
	var typed *RefusalError
	if !errors.As(wrapped, &typed) || typed != refusal {
		t.Fatal("errors.As lost the refusal classification through context")
	}
	if NewRefusal(nil) != nil {
		t.Fatal("NewRefusal(nil) must stay nil")
	}
}

func TestPluginRefusalSources(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	oversized := filepath.Join(dir, "oversized.json")
	if err := os.WriteFile(oversized, make([]byte, MaxManifestBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	trust := &Trust{keys: map[string]ed25519.PublicKey{"release": make(ed25519.PublicKey, ed25519.PublicKeySize)}}
	locks := &Locks{Pins: map[string]string{"fixture.wasm": strings.Repeat("0", 64)}}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"package", func() error { _, err := ReadPackage(nil); return err }()},
		{"manifest", (&PluginManifest{}).Validate()},
		{"manifest file", func() error { _, err := LoadPluginManifest(oversized); return err }()},
		{"bounded input", func() error { _, err := readBoundedInput(oversized, MaxManifestBytes); return err }()},
		{"archive name", CheckArchiveName("wrong.mvplugin", &PluginManifest{ID: "fixture"})},
		{"version floor", CheckMinMillivolt("999.0.0")},
		{"source reference", func() error { _, err := parseGitHubRef("https://evil.invalid/x"); return err }()},
		{"release tag", func() error { _, err := releaseTagVersion("latest"); return err }()},
		{"plain directory", RequirePlainDir(file)},
		{"regular file", requireRegularFile(dir)},
		{"invalid id", errInvalidPluginID("../escape")},
		{"not installed", errPluginNotInstalled("absent")},
		{"unsigned source", func() error { _, err := installSignature(&PluginManifest{}, nil, false); return err }()},
		{"trust", trust.Verify(&PluginManifest{})},
		{"pin mismatch", locks.Check("fixture.wasm", strings.Repeat("1", 64))},
		{"neutralized entry", guestEntryError(NewRefusal(errors.New("invalid package")))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				t.Fatal("domain source returned nil")
			}
			var refusal *RefusalError
			if !errors.As(tc.err, &refusal) {
				t.Fatalf("error %T %v is not a RefusalError", tc.err, tc.err)
			}
		})
	}
}

func TestGitHubSourceErrorClassification(t *testing.T) {
	assetURL := "https://github.com/owner/repo/releases/download/0.1.0/fixture.mvplugin"
	for _, tc := range []struct {
		name       string
		status     int
		transport  error
		wantRefuse bool
	}{
		{"not found", http.StatusNotFound, nil, true},
		{"upstream fault", http.StatusServiceUnavailable, nil, false},
		{"request timeout", http.StatusRequestTimeout, nil, false},
		{"rate limit", http.StatusTooManyRequests, nil, false},
		{"transport timeout", 0, context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := NewGitHubSourceWithTransport(sourceRoundTrip(func(req *http.Request) (*http.Response, error) {
				if tc.transport != nil {
					return nil, tc.transport
				}
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}))
			_, err := source.fetchBytes(context.Background(), assetURL, 1024)
			if err == nil {
				t.Fatal("source returned nil error")
			}
			var refusal *RefusalError
			if got := errors.As(err, &refusal); got != tc.wantRefuse {
				t.Fatalf("RefusalError = %v, want %v: %T %v", got, tc.wantRefuse, err, err)
			}
			if tc.transport != nil && !errors.Is(err, tc.transport) {
				t.Fatalf("transport cause lost: %v", err)
			}
		})
	}
}
