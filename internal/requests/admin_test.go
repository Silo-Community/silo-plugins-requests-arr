package requests

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

// fakeConfig stores entries the way Silo does and passes them back at the next
// start.
type fakeConfig struct {
	entries map[string]map[string]any
	fail    error
}

func (c *fakeConfig) SetGlobalConfigEntry(_ context.Context, key string, value map[string]any) error {
	if c.fail != nil {
		return c.fail
	}
	if _, err := structpb.NewStruct(value); err != nil {
		return err
	}
	c.entries[key] = value
	return nil
}

type adminPage struct {
	t      *testing.T
	admin  *Admin
	config *fakeConfig
	w      *world
}

func newAdminPage(t *testing.T) *adminPage {
	w := newWorld(t)
	config := &fakeConfig{entries: map[string]map[string]any{}}
	return &adminPage{t: t, w: w, config: config, admin: NewAdmin(w.plugin, func() Config { return config })}
}

var adminHeaders = map[string]string{"X-Silo-User-Id": "9", "X-Silo-User-Role": "admin", "Content-Type": "application/json"}

func (p *adminPage) call(method, path string, headers map[string]string, body any) (int32, map[string]any) {
	p.t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := p.admin.Handle(p.t.Context(), &pluginv1.HandleHTTPRequest{Method: method, Path: path, Headers: headers, Body: raw})
	if err != nil {
		p.t.Fatal(err)
	}
	var out map[string]any
	_ = json.Unmarshal(resp.GetBody(), &out)
	if strings.Contains(string(resp.GetBody()), arrtest.Key) {
		p.t.Errorf("%s %s answers with an API key", method, path)
	}
	return resp.GetStatusCode(), out
}

func (p *adminPage) post(path string, body map[string]any) (int32, map[string]any) {
	p.t.Helper()
	return p.call("POST", "/settings/"+path, adminHeaders, body)
}

func (p *adminPage) form(slot, url string, changes map[string]any) map[string]any {
	out := map[string]any{
		"slot": slot, "url": url, "api_key": arrtest.Key, "root_folder": arrtest.Folder, "quality_profile_id": arrtest.ProfileHD,
		"search_on_add": true, "monitor_movies": true, "minimum_availability": "released", "monitor": "all", "series_type": "standard",
	}
	maps.Copy(out, changes)
	return out
}

func fieldError(result map[string]any, field string) string {
	fields, _ := result["fields"].(map[string]any)
	message, _ := fields[field].(string)
	return message
}

func TestSettingsPageIsForAdministrators(t *testing.T) {
	p := newAdminPage(t)
	for name, headers := range map[string]map[string]string{
		"nobody": {}, "a user": {"X-Silo-User-Id": "2", "X-Silo-User-Role": "user", "Content-Type": "application/json"},
		"a role without an account": {"X-Silo-User-Role": "admin", "Content-Type": "application/json"},
	} {
		for _, route := range []string{"GET /settings", "GET /settings/data", "POST /settings/check", "POST /settings/save", "POST /settings/remove"} {
			method, path, _ := strings.Cut(route, " ")
			if code, _ := p.call(method, path, headers, p.form("radarr", p.w.radarr.URL, nil)); code != http.StatusForbidden {
				t.Errorf("%s got %d from %s", name, code, route)
			}
		}
	}
	if len(p.config.entries) != 0 {
		t.Errorf("saved %v", p.config.entries)
	}
}

// What a form on another site can send is not taken.
func TestSettingsRefuseCrossSiteRequests(t *testing.T) {
	p := newAdminPage(t)
	for _, change := range []map[string]string{
		{"Content-Type": "text/plain"}, {"Content-Type": "application/x-www-form-urlencoded"}, {"Content-Type": "multipart/form-data; boundary=x"},
		{"Content-Type": ""}, {"Content-Type": "text/plain; application/json"}, {"Origin": "null"},
	} {
		headers := maps.Clone(adminHeaders)
		maps.Copy(headers, change)
		for _, action := range []string{"save", "remove", "check"} {
			if code, _ := p.call("POST", "/settings/"+action, headers, p.form("radarr", p.w.radarr.URL, nil)); code != http.StatusUnsupportedMediaType {
				t.Errorf("%s with %v got %d", action, change, code)
			}
		}
	}
	if code, _ := p.call("GET", "/settings/save", adminHeaders, nil); code != http.StatusNotFound {
		t.Errorf("a GET that changes something got %d", code)
	}
}

func TestSaveServer(t *testing.T) {
	p := newAdminPage(t)
	p.w.configure(func(s settings) { clear(s) })
	code, result := p.post("save", p.form("radarr", p.w.radarr.URL+"/", map[string]any{"tags": []int{7, 8}, "search_on_add": false}))
	if code != http.StatusOK {
		t.Fatalf("save got %d %v", code, result)
	}
	raw, err := os.ReadFile("../../silo-requests/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	declared, err := manifest.Load(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.ValidateManifestGlobalValue(declared, "radarr", p.config.entries["radarr"]); err != nil {
		t.Errorf("the saved settings do not fit the manifest: %v", err)
	}
	// It works at once, and again after a restart with what Silo stored.
	restarted := New(func() Host { return p.w.host })
	restarted.now = p.w.clock.now
	value, _ := structpb.NewStruct(p.config.entries["radarr"])
	if err := restarted.Configure(t.Context(), []*pluginv1.ConfigEntry{{Key: "radarr", Value: value}, {Key: "sonarr", Value: &structpb.Struct{}}}); err != nil {
		t.Fatal(err)
	}
	for name, server := range map[string]*Server{"running": p.w.plugin, "restarted": restarted} {
		got := server.current()["radarr"]
		if got == nil || got.APIKey != arrtest.Key || got.URL != p.w.radarr.URL || got.SearchOnAdd || !got.MonitorMovies || len(got.Tags) != 1 {
			t.Errorf("%s plugin has %+v", name, got)
		}
		if len(server.current()) != 1 {
			t.Errorf("%s plugin has servers nobody set up: %v", name, server.current())
		}
	}

	// The saved key serves the same address and no other.
	if code, result := p.post("save", p.form("radarr", p.w.radarr.URL, map[string]any{"api_key": ""})); code != http.StatusOK {
		t.Errorf("saving without the key again got %d %v", code, result)
	}
	asked := false
	other := arrtest.NewRadarr(t, p.w.clock.now)
	other.Intercept(func(http.ResponseWriter, *http.Request) bool { asked = true; return false })
	for _, action := range []string{"check", "save"} {
		if _, result := p.post(action, p.form("radarr", other.URL, map[string]any{"api_key": ""})); fieldError(result, "api_key") == "" {
			t.Errorf("%s at a new address without the key: %v", action, result)
		}
	}
	if asked {
		t.Error("the saved API key went to another address")
	}

	p.config.fail = errors.New("database is down")
	if code, _ := p.post("save", p.form("radarr", p.w.radarr.URL, map[string]any{"minimum_availability": "announced"})); code != http.StatusBadGateway || p.w.plugin.current()["radarr"].MinimumAvailability != "released" {
		t.Errorf("a failed save got %d and was used anyway", code)
	}
}

func TestSaveRefusesWhatWouldNotWork(t *testing.T) {
	p := newAdminPage(t)
	w := p.w
	for name, test := range map[string]struct {
		form  map[string]any
		field string
		want  string
	}{
		"not an address":         {p.form("radarr", "radarr:7878", nil), "url", "Enter an address that starts with http:// or https://."},
		"credentials":            {p.form("radarr", "http://me:pw@radarr", nil), "url", "Remove the username and password from the address."},
		"script":                 {p.form("radarr", "javascript:alert(1)", nil), "url", "Enter an address that starts with http:// or https://."},
		"wrong application":      {p.form("radarr", w.sonarr.URL, nil), "url", "This is Sonarr, not Radarr."},
		"wrong key":              {p.form("radarr", w.radarr.URL, map[string]any{"api_key": "x"}), "url", "Radarr does not accept the API key."},
		"no profile":             {p.form("radarr", w.radarr.URL, map[string]any{"quality_profile_id": 0}), "quality_profile_id", "Choose a quality profile."},
		"no folder":              {p.form("radarr", w.radarr.URL, map[string]any{"root_folder": "/elsewhere"}), "root_folder", "Choose a root folder."},
		"Standard that gets 4K":  {p.form("radarr", w.radarr.URL, map[string]any{"quality_profile_id": arrtest.ProfileAny}), "quality_profile_id", "This profile allows 4K. Choose one without 2160p, or people without 4K access could get 4K."},
		"4K that cannot":         {p.form("radarr_4k", w.radarr4.URL, nil), "quality_profile_id", "This profile does not allow 4K. Choose one that allows 2160p."},
		"anime profile":          {p.form("radarr", w.radarr.URL, map[string]any{"anime_enabled": true, "anime_quality_profile_id": arrtest.ProfileUHD}), "anime_quality_profile_id", "This profile allows 4K. Choose one without 2160p, or people without 4K access could get 4K."},
		"one server for both":    {p.form("radarr_4k", w.radarr.URL, map[string]any{"quality_profile_id": arrtest.ProfileUHD}), "url", "Already used for Radarr. Standard and 4K need separate servers."},
		"unknown monitor choice": {p.form("sonarr", w.sonarr.URL, map[string]any{"monitor": "none"}), "monitor", "Choose one from the list."},
	} {
		if code, result := p.post("save", test.form); code != http.StatusUnprocessableEntity || fieldError(result, test.field) != test.want {
			t.Errorf("%s: got %d %v", name, code, result)
		}
	}
	w.configure(func(s settings) { delete(s, "radarr"); delete(s, "radarr_4k") })
	if _, result := p.post("save", p.form("radarr_4k", w.radarr4.URL, map[string]any{"quality_profile_id": arrtest.ProfileUHD})); fieldError(result, "url") != "Set up Radarr first." {
		t.Errorf("4K without Standard: %v", result)
	}
	if len(p.config.entries) != 0 {
		t.Errorf("saved %v", p.config.entries)
	}
}

func TestRemoveServer(t *testing.T) {
	p := newAdminPage(t)
	if code, _ := p.post("remove", map[string]any{"slot": "sonarr"}); code != http.StatusConflict {
		t.Errorf("removing Sonarr before 4K Sonarr got %d", code)
	}
	for _, slot := range []string{"sonarr_4k", "sonarr"} {
		if code, _ := p.post("remove", map[string]any{"slot": slot}); code != http.StatusOK || p.w.plugin.current()[slot] != nil || len(p.config.entries[slot]) != 0 {
			t.Errorf("removing %s got %d", slot, code)
		}
	}
}

func TestSettingsPageShowsNoKeysAndRunsOnlyItsOwnScript(t *testing.T) {
	p := newAdminPage(t)
	_, data := p.call("GET", "/settings/data", adminHeaders, nil)
	if servers, _ := data["servers"].([]any); len(servers) != 4 {
		t.Errorf("data = %v", data)
	}
	nonces := map[string]bool{}
	for range 2 {
		resp, err := p.admin.Handle(t.Context(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: "/settings", Headers: map[string]string{
			"X-Silo-User-Id": "9", "X-Silo-User-Role": "admin", "X-Silo-Theme": `"><script>alert(1)</script>`,
		}})
		if err != nil {
			t.Fatal(err)
		}
		page := string(resp.GetBody())
		if strings.Contains(page, "alert(1)") || strings.Contains(page, "{{") || strings.Contains(page, "innerHTML") {
			t.Error("the page has something in it that it should not")
		}
		_, rest, _ := strings.Cut(page, "script-src 'nonce-")
		nonce, _, _ := strings.Cut(rest, "'")
		if nonce == "" || strings.Count(page, `<script nonce="`+nonce+`">`) != 1 || strings.Count(page, "<script") != 1 {
			t.Error("the policy does not fit the page's script")
		}
		nonces[nonce] = true
	}
	if len(nonces) != 2 {
		t.Error("two pages share a nonce")
	}
}
