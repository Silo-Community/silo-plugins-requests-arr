package main

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

func TestEmbeddedManifestLoads(t *testing.T) {
	m, err := publicmanifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatalf("LoadWithChecksum: %v", err)
	}
	if m.GetPluginId() != "silo.requests.arr" {
		t.Fatalf("plugin_id = %q", m.GetPluginId())
	}
	caps := m.GetCapabilities()
	if len(caps) != 1 || caps[0].GetType() != "request_system.v1" || caps[0].GetId() != "requests" {
		t.Fatalf("expected only the requests system, got %v", caps)
	}
	system := caps[0].GetRequestSystem()
	if !system.GetSupportsRules() || system.GetWholeSeriesOnly() || system.GetImportFromRouter() != "arr" {
		t.Fatalf("expected rules, season selection and import of saved arr connections, got %v", system)
	}
}

// The monitor select must offer exactly the policies the plugin accepts, and
// default to the policy the plugin falls back to, so the form never shows a
// policy other than the one Sonarr receives.
func TestMonitorFieldMatchesSeriesMonitorPolicies(t *testing.T) {
	m, err := publicmanifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatalf("LoadWithChecksum: %v", err)
	}
	for _, key := range []string{"sonarr", "sonarr_4k", "more_sonarr"} {
		var values []string
		for _, schema := range m.GetGlobalConfigSchema() {
			if schema.GetKey() != key {
				continue
			}
			for _, field := range schema.GetAdminForm().GetFields() {
				if field.GetKey() != "monitor" {
					continue
				}
				if got := field.GetDefaultValue().GetStringValue(); got != arr.DefaultSeriesMonitorPolicy {
					t.Errorf("%s monitor default_value = %q, want %q", key, got, arr.DefaultSeriesMonitorPolicy)
				}
				for _, option := range field.GetOptions() {
					values = append(values, option.GetValue())
				}
			}
		}
		if !slices.Equal(values, arr.SeriesMonitorPolicies) {
			t.Errorf("%s monitor options = %v, want %v", key, values, arr.SeriesMonitorPolicies)
		}
	}
}

func TestAPIKeysAreMarkedSecret(t *testing.T) {
	m, err := publicmanifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetGlobalConfigSchema()) != 6 {
		t.Fatalf("%d settings, want 6", len(m.GetGlobalConfigSchema()))
	}
	for _, schema := range m.GetGlobalConfigSchema() {
		var parsed struct {
			Properties map[string]struct {
				WriteOnly bool `json:"writeOnly"`
			} `json:"properties"`
		}
		if err := json.Unmarshal([]byte(schema.GetJsonSchema()), &parsed); err != nil || !parsed.Properties["api_key"].WriteOnly {
			t.Errorf("%s: the API key is not marked secret (%v)", schema.GetKey(), err)
		}
		// The saved key must not follow a changed address, and nothing is saved unchecked.
		if !schema.GetCheckBeforeSave() || !slices.Equal(schema.GetDestinationFields(), []string{"url"}) {
			t.Errorf("%s is saved without its checks", schema.GetKey())
		}
		key := schema.GetKey()
		if schema.GetRepeatable() {
			key = config.EntryKey(key, "a1")
		}
		if err := config.ValidateManifestGlobalValue(m, key, map[string]any{}); err != nil {
			t.Errorf("%s cannot be emptied: %v", schema.GetKey(), err)
		}
	}
}
