package config

import "testing"

func TestRedactProviderHeaders(t *testing.T) {
	values := map[string]any{
		"name": "live",
		"providers": map[string]any{
			"p": map[string]any{
				"headers": map[string]any{
					"Authorization":   "Bearer secret",
					"Cookie":          "session=secret",
					"X-Trace":         "visible",
					"x-prompt-tokens": "5",
				},
			},
			"opaque": "kept",
		},
	}
	redacted := RedactProviderHeaders(values, "[removed]")
	providers := redacted["providers"].(map[string]any)
	headers := providers["p"].(map[string]any)["headers"].(map[string]any)
	for _, key := range []string{"Authorization", "Cookie"} {
		if headers[key] != "[removed]" {
			t.Errorf("%s = %v, want the marker", key, headers[key])
		}
	}
	for _, key := range []string{"X-Trace", "x-prompt-tokens"} {
		if headers[key] == "[removed]" {
			t.Errorf("%s was redacted, want a non-credential value preserved", key)
		}
	}
	if providers["opaque"] != "kept" || redacted["name"] != "live" {
		t.Fatal("non-provider values were not preserved")
	}
	original := values["providers"].(map[string]any)["p"].(map[string]any)["headers"].(map[string]any)
	if original["Authorization"] != "Bearer secret" {
		t.Fatal("RedactProviderHeaders mutated its input")
	}
}

func TestRedactProviderHeadersWithoutProviders(t *testing.T) {
	values := map[string]any{"name": "live"}
	redacted := RedactProviderHeaders(values, "[removed]")
	if redacted["name"] != "live" {
		t.Fatal("a document without providers lost a value")
	}
	if _, ok := redacted["providers"]; ok {
		t.Fatal("a document without providers gained one")
	}
}

func TestRedactProviderHeadersNativeMap(t *testing.T) {
	cfg := Default()
	if cfg.Providers == nil {
		cfg.Providers = map[string]ProviderOverride{}
	}
	cfg.Providers["p"] = ProviderOverride{Headers: map[string]string{
		"Authorization": "Bearer secret",
		"X-Trace":       "visible",
	}}
	values := cfg.Map()
	redacted := RedactProviderHeaders(values, "[removed]")
	providers, ok := redacted["providers"].(map[string]ProviderOverride)
	if !ok {
		t.Fatalf("providers = %T, want the native map[string]ProviderOverride shape", redacted["providers"])
	}
	headers := providers["p"].Headers
	if headers["Authorization"] != "[removed]" {
		t.Errorf("Authorization = %q, want the marker", headers["Authorization"])
	}
	if headers["X-Trace"] != "visible" {
		t.Errorf("X-Trace = %q, want the non-credential value preserved", headers["X-Trace"])
	}
	original, ok := values["providers"].(map[string]ProviderOverride)
	if !ok {
		t.Fatalf("Map providers = %T, want map[string]ProviderOverride", values["providers"])
	}
	if original["p"].Headers["Authorization"] != "Bearer secret" {
		t.Fatal("RedactProviderHeaders mutated the native Config.Map value")
	}
}

// TestRedactStatusError pins the shared status-error redaction owner behind both
// RedactLastReload (last_reload.error) and RedactBackupStatus
// (backup.db_path_error, V-N2): the error text becomes the marker, the other
// members survive so the outcome stays visible, the input is never mutated, and
// non-object shapes pass through unchanged.
func TestRedactStatusError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		redact func(any, string) any
		field  string
	}{
		{"last_reload", RedactLastReload, "error"},
		{"backup", RedactBackupStatus, "db_path_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := map[string]any{
				tc.field:  "config key \"db_path\": rejected secret-value",
				"outcome": "error",
			}
			out := tc.redact(doc, "[removed]").(map[string]any)
			if out[tc.field] != "[removed]" {
				t.Fatalf("%s = %v, want the marker", tc.field, out[tc.field])
			}
			if out["outcome"] != "error" {
				t.Fatalf("outcome = %v, want the metadata preserved", out["outcome"])
			}
			if doc[tc.field] == "[removed]" {
				t.Fatal("redaction mutated the input document")
			}
			// An absent or blank error field is left alone (no marker injected).
			blank := map[string]any{"outcome": "ok"}
			blankOut := tc.redact(blank, "[removed]").(map[string]any)
			if blankOut[tc.field] != nil {
				t.Fatalf("blank document gained %s = %v", tc.field, blankOut[tc.field])
			}
			// Non-object shapes pass through unchanged.
			rawOut := tc.redact("raw", "[removed]")
			if rawOut != "raw" {
				t.Fatalf("non-object shape changed: %v", rawOut)
			}
		})
	}
}
