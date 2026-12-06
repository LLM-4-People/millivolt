package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

type pluginDeadlineTransport struct{}

func (pluginDeadlineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, context.DeadlineExceeded
}

type pluginErrorSource struct{ err error }

func (s pluginErrorSource) Fetch(context.Context, string) (plugins.FetchedPlugin, error) {
	return plugins.FetchedPlugin{}, s.err
}

// newPluginTestRuntime is the one runtime fixture for the cmd/proxy plugin
// tests: a fresh runtime closed at test cleanup. Every test that needs a
// plain runtime calls it; the only inline plugins.NewRuntime constructions
// allowed beside it are listed by tests/python/repository.py
// (test_plugin_runtime_constructions_use_the_shared_fixture), because they
// have a different contract: re-executed child arms that must os.Exit, the
// delivery fixture that loads a directory and registers no close, and one
// deliberately trapping guest.
func newPluginTestRuntime(t *testing.T) *plugins.Runtime {
	t.Helper()
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	return runtime
}

func pluginMutationTrust(t *testing.T) (*config.Config, *plugins.Trust) {
	t.Helper()
	cfg := pluginDirConfig(t)
	cfg.PluginDownloadsEnabled = true
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg.PluginTrustFile = writePluginTrust(t, pub)
	trust, err := plugins.LoadTrust(cfg.PluginTrustFile)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, trust
}

func servePluginMutation(t *testing.T, handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// TestAdminPluginRemoteInstallTimeoutIs500 drives the production GitHub source
// through http.Client.Do and the real remote-install handler. The transport
// failure is a *url.Error wrapping context.DeadlineExceeded, not a domain
// refusal, so automation must see a retryable server fault.
func TestAdminPluginRemoteInstallTimeoutIs500(t *testing.T) {
	cfg, trust := pluginMutationTrust(t)
	source := plugins.NewGitHubSourceWithTransport(pluginDeadlineTransport{})
	_, fetchErr := source.Fetch(context.Background(), "github:owner/repo@v0.1.0")
	var urlErr *url.Error
	if !errors.As(fetchErr, &urlErr) || !errors.Is(fetchErr, context.DeadlineExceeded) {
		t.Fatalf("Fetch error = %T %v, want *url.Error wrapping context.DeadlineExceeded", fetchErr, fetchErr)
	}

	rec := servePluginMutation(t, handlePluginInstall(cfg, trust, source),
		pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"source":"github:owner/repo@v0.1.0"}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("remote install timeout status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), context.DeadlineExceeded.Error()) {
		t.Fatalf("remote install timeout body = %q", rec.Body.String())
	}
}

// TestAdminPluginDomainRefusalsAre400 exercises one representative domain
// refusal through every admin mutation arm. The core and transport owners mark
// these causes at source; the shared HTTP mapper does not infer domain status
// from message text.
func TestAdminPluginDomainRefusalsAre400(t *testing.T) {
	cfg, trust := pluginMutationTrust(t)
	for _, tc := range []struct {
		name    string
		handler http.Handler
		request *http.Request
		want    string
	}{
		{"verify", handlePlugins(nil, cfg, nil, nil, nil), pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`), "plugin runtime is not loaded"},
		{"pin", handlePlugins(nil, cfg, nil, nil, nil), pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`), "plugin dir is required"},
		{"upload install", handlePluginInstall(cfg, nil, nil), multipartPluginRequest(t, []byte("not a zip")), "invalid zip"},
		{"remote install", handlePluginInstall(cfg, trust, plugins.NewGitHubSource()), pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"source":"https://evil.invalid/x"}`), "host is not allowed"},
		{"inbox", handlePluginInstall(cfg, nil, nil), pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"action":"install_inbox"}`), "plugin_inbox_dir"},
		{"uninstall", handlePluginUninstall(cfg), pluginJSONRequest(http.MethodPost, "/admin/plugins/uninstall", `{"id":"../escape"}`), "invalid plugin id"},
		{"updates check", handlePluginUpdatesCheck(cfg, trust, pluginErrorSource{}), pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=../escape", ""), "invalid plugin id"},
		{"update", handlePluginUpdate(nil, cfg, trust, pluginFakeSource{}), pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"absent"}`), "not installed"},
		{"rollback", handlePluginRollback(nil, cfg, trust), pluginJSONRequest(http.MethodPost, "/admin/plugins/rollback", `{"id":"../escape"}`), "invalid plugin id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := servePluginMutation(t, tc.handler, tc.request)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("domain refusal status = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("domain refusal body = %q, want %q", rec.Body.String(), tc.want)
			}
		})
	}
}

// TestAdminPluginStorageFailuresAre500 covers raw operational failures across
// the same nine arms. None carries RefusalError, so fail-closed status mapping
// must answer 500 even when no CommitError wrapper is present.
func TestAdminPluginStorageFailuresAre500(t *testing.T) {
	t.Run("verify", func(t *testing.T) {
		cfg := pluginDirConfig(t)
		cfg.PluginDir = filepath.Join(t.TempDir(), "absent")
		rec := servePluginMutation(t, handlePlugins(newPluginTestRuntime(t), cfg, nil, nil, nil),
			pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("verify storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("pin", func(t *testing.T) {
		cfg := pluginDirConfig(t)
		cfg.PluginDir = filepath.Join(t.TempDir(), "absent")
		rec := servePluginMutation(t, handlePlugins(newPluginTestRuntime(t), cfg, nil, nil, nil),
			pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("pin storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("upload install", func(t *testing.T) {
		cfg := pluginDirConfig(t)
		cfg.PluginDir = filepath.Join(t.TempDir(), "absent")
		rec := servePluginMutation(t, handlePluginInstall(cfg, nil, nil),
			multipartPluginRequest(t, pluginArchiveBytes(t, "fixture", "0.1.0", "", nil)))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("upload storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("remote install", func(t *testing.T) {
		cfg, trust := pluginMutationTrust(t)
		source := pluginErrorSource{err: &fs.PathError{Op: "open", Path: "source", Err: os.ErrPermission}}
		rec := servePluginMutation(t, handlePluginInstall(cfg, trust, source),
			pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"source":"github:owner/repo@v0.1.0"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("remote storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("inbox", func(t *testing.T) {
		cfg := pluginDirConfig(t)
		cfg.PluginInboxDir = filepath.Join(t.TempDir(), "absent")
		rec := servePluginMutation(t, handlePluginInstall(cfg, nil, nil),
			pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"action":"install_inbox"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("inbox storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("uninstall", func(t *testing.T) {
		cfg := pluginDirConfig(t)
		if err := os.WriteFile(cfg.PluginLockFile, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := servePluginMutation(t, handlePluginUninstall(cfg),
			pluginJSONRequest(http.MethodPost, "/admin/plugins/uninstall", `{"id":"fixture"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("uninstall storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("updates check", func(t *testing.T) {
		cfg, trust := pluginMutationTrust(t)
		if err := os.WriteFile(cfg.PluginLockFile, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := servePluginMutation(t, handlePluginUpdatesCheck(cfg, trust, pluginErrorSource{}),
			pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=fixture", ""))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("check storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("update", func(t *testing.T) {
		cfg, trust, key := trustedPluginUpdateFixture(t)
		if err := os.Remove(filepath.Join(cfg.PluginDir, "fixture.mvplugin")); err != nil {
			t.Fatal(err)
		}
		source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
		rec := servePluginMutation(t, handlePluginUpdate(nil, cfg, trust, source),
			pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@0.2.0"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("update storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("rollback", func(t *testing.T) {
		cfg, trust, key := trustedPluginUpdateFixture(t)
		source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
		rec := servePluginMutation(t, handlePluginUpdate(nil, cfg, trust, source),
			pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@0.2.0"}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("fixture update: %d %s", rec.Code, rec.Body.String())
		}
		if err := os.Remove(filepath.Join(cfg.PluginDir, "fixture.mvplugin.prev")); err != nil {
			t.Fatal(err)
		}
		rec = servePluginMutation(t, handlePluginRollback(nil, cfg, trust),
			pluginJSONRequest(http.MethodPost, "/admin/plugins/rollback", `{"id":"fixture"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("rollback storage status = %d: %s", rec.Code, rec.Body.String())
		}
	})
}

// TestAdminPluginInboxCleanupWarningStaysSuccess pins M11 at the wire: once the
// install commits, failure to remove its inbox source is a logged warning, not
// a mutation error. A read-only inbox directory makes that cleanup fail while
// leaving the archive readable and the install itself writable elsewhere.
func TestAdminPluginInboxCleanupWarningStaysSuccess(t *testing.T) {
	buf, restore := logtest.Capture()
	t.Cleanup(restore)
	cfg := pluginDirConfig(t)
	cfg.PluginInboxDir = t.TempDir()
	archive := writePluginArchive(t, cfg.PluginInboxDir, "fixture", pluginArchiveBytes(t, "fixture", "0.1.0", "", nil))
	if err := os.Chmod(cfg.PluginInboxDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg.PluginInboxDir, 0o700) })

	rec := servePluginMutation(t, handlePluginInstall(cfg, nil, nil),
		pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"action":"install_inbox"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("post-commit cleanup status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var report inboxInstallReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Installed) != 1 || len(report.Failed) != 0 {
		t.Fatalf("inbox report = %+v", report)
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("unremovable inbox archive was not preserved: %v", err)
	}
	if !strings.Contains(buf.String(), "removing it failed") {
		t.Fatalf("cleanup warning missing from logs: %q", buf.String())
	}
}
