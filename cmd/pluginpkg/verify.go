package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

type verifyReport struct {
	Descriptors int
	Failures    uint64
	Denials     uint64
}

// verifyPackage proves the produced archive against the real core owners
// before it is written: the package reader, the signature trust boundary,
// the version floor, and a full runtime load plus one recorded request in
// both trust arms (configured trust and development mode). A guest that
// cannot run on the host never leaves the producer.
func verifyPackage(raw []byte, archiveName, signer string, pub ed25519.PublicKey, verifyProvider string) (*verifyReport, error) {
	pkg, err := plugins.ReadPackage(raw)
	if err != nil {
		return nil, err
	}
	if err := plugins.CheckArchiveName(archiveName, pkg.Manifest); err != nil {
		return nil, err
	}
	if err := plugins.CheckMinMillivolt(pkg.Manifest.MinMillivolt); err != nil {
		return nil, err
	}

	staging, err := os.MkdirTemp("", "millivolt-pluginpkg-verify-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	if err := os.WriteFile(filepath.Join(staging, archiveName), raw, 0o600); err != nil {
		return nil, err
	}

	// Trust-configured arm: the signer's public key goes through the real
	// trust file loader, so the produced package satisfies the same boundary
	// an operator-configured deployment enforces.
	trustPath := filepath.Join(staging, "trust.json")
	trustDoc := map[string]any{
		"keys": []map[string]string{{"id": signer, "ed25519_public": hex.EncodeToString(pub)}},
	}
	trustRaw, err := json.Marshal(trustDoc)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(trustPath, trustRaw, 0o600); err != nil {
		return nil, err
	}
	trust, err := plugins.LoadTrust(trustPath)
	if err != nil {
		return nil, err
	}
	if err := trust.Verify(pkg.Manifest); err != nil {
		return nil, err
	}
	report, err := loadAndPublish(staging, pkg.Manifest, trust, verifyProvider)
	if err != nil {
		return nil, fmt.Errorf("trust-configured load: %w", err)
	}

	// Development arm: no trust store, the same archive must load and run.
	devReport, err := loadAndPublish(staging, pkg.Manifest, nil, verifyProvider)
	if err != nil {
		return nil, fmt.Errorf("development load: %w", err)
	}
	report.Descriptors += devReport.Descriptors
	report.Failures += devReport.Failures
	report.Denials += devReport.Denials
	return report, nil
}

// loadAndPublish instantiates the archive through the boot policy boundary
// and delivers one recorded request. The provider label comes from the
// demo's declaration (default neutral), so a filtering guest still runs its
// declaration path. Guest failures refuse the package; a self-reported
// plugin_version must equal the manifest version.
func loadAndPublish(dir string, manifest *plugins.PluginManifest, trust *plugins.Trust, verifyProvider string) (report *verifyReport, err error) {
	ctx := context.Background()
	runtime, err := plugins.NewRuntime(ctx)
	if err != nil {
		return nil, err
	}
	// A guest whose only nonzero return is mv_shutdown fails at Close, so the
	// deferred close error must refuse the package too. An earlier
	// load/publish error keeps priority: the close error never masks it.
	defer func() {
		if closeErr := runtime.Close(ctx); closeErr != nil && err == nil {
			report = nil
			err = closeErr
		}
	}()
	if err := runtime.LoadDirWithPolicy(ctx, dir, trust, nil); err != nil {
		return nil, err
	}
	provider := verifyProvider
	if provider == "" {
		provider = "example.test"
	}
	now := time.Now()
	runtime.PublishRecord(ctx, &metrics.Record{
		ID:         "pluginpkg-verify",
		Provider:   provider,
		Model:      "model-a",
		Client:     "pluginpkg",
		StatusCode: 200,
		Start:      now,
		End:        now.Add(5 * time.Millisecond),
	})
	if failures := runtime.Failures(); failures != 0 {
		return nil, fmt.Errorf("guest failed %d calls during verification", failures)
	}
	status := runtime.Status()
	for _, ui := range status.Descriptors {
		for _, panel := range ui.Panels {
			if version, ok := panel.Data["plugin_version"]; ok && version != manifest.Version {
				return nil, fmt.Errorf("panel plugin_version %q does not match manifest version %q", version, manifest.Version)
			}
		}
	}
	return &verifyReport{
		Descriptors: len(status.Descriptors),
		Failures:    runtime.Failures(),
		Denials:     runtime.Denials(),
	}, nil
}
