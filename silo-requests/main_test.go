package main

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

// A server whose SDK does not know request_system.v1 refuses the whole plugin,
// so the capability must never move into the other plugin's manifest.
func TestManifest(t *testing.T) {
	m, err := manifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatal(err)
	}
	if m.GetPluginId() != "silo.requests" || m.GetPresentation().GetDisplayName() != "Silo Requests" {
		t.Errorf("the plugin is %s %q", m.GetPluginId(), m.GetPresentation().GetDisplayName())
	}
	if len(m.GetCapabilities()) != 1 || m.GetCapabilities()[0].GetType() != "request_system.v1" {
		t.Errorf("capabilities = %v", m.GetCapabilities())
	}
}

func TestAPIKeysAreMarkedSecret(t *testing.T) {
	m, err := manifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetGlobalConfigSchema()) != 4 {
		t.Fatalf("%d settings, want 4", len(m.GetGlobalConfigSchema()))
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
		if err := config.ValidateManifestGlobalValue(m, schema.GetKey(), map[string]any{}); err != nil {
			t.Errorf("%s cannot be emptied: %v", schema.GetKey(), err)
		}
	}
}
