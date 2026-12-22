package requests

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

//go:embed settings.html
var settingsPage string

// Config saves an entry of the plugin's configuration in Silo.
// *runtimehost.Client implements it.
type Config interface {
	SetGlobalConfigEntry(ctx context.Context, key string, value map[string]any) error
}

// Admin serves the settings page. Silo passes only an administrator's requests
// to it, and Admin checks that again.
type Admin struct {
	pluginv1.UnimplementedHttpRoutesServer
	server *Server
	config func() Config // returns nil until Silo has connected
	saving sync.Mutex
}

// NewAdmin returns the settings page of server.
func NewAdmin(server *Server, config func() Config) *Admin {
	return &Admin{server: server, config: config}
}

// checkTimeout bounds a connection test. An administrator is waiting.
const checkTimeout = 20 * time.Second

// Handle answers one request to the page.
func (a *Admin) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	viewer, ok := httproute.ViewerOf(req)
	if !ok || !viewer.Admin {
		return problem(http.StatusForbidden, "Only an administrator can open this page."), nil
	}
	switch route := req.GetMethod() + " " + req.GetPath(); route {
	case "GET /settings":
		return a.page(viewer), nil
	case "GET /settings/data":
		return answer(http.StatusOK, a.data()), nil
	case "POST /settings/check", "POST /settings/save", "POST /settings/remove":
		// The launch cookie comes along with a form another site on the same
		// domain submits. Such a form cannot send JSON, and Silo grants no
		// other origin permission to do so with a script.
		media, _, err := mime.ParseMediaType(httproute.Header(req, "Content-Type"))
		if err != nil || media != "application/json" || httproute.Header(req, "Origin") == "null" {
			return problem(http.StatusUnsupportedMediaType, "Send JSON from the settings page."), nil
		}
		var form settingsForm
		if err := json.Unmarshal(req.GetBody(), &form); err != nil {
			return problem(http.StatusBadRequest, "The settings could not be read."), nil
		}
		in, ok := slotByKey(form.Slot)
		if !ok {
			return problem(http.StatusBadRequest, "There is no such server."), nil
		}
		ctx, cancel := context.WithTimeout(ctx, checkTimeout)
		defer cancel()
		switch strings.TrimPrefix(route, "POST /settings/") {
		case "check":
			return a.check(ctx, in, form.service), nil
		case "save":
			return a.save(ctx, in, form.service), nil
		}
		return a.remove(ctx, in), nil
	}
	return problem(http.StatusNotFound, "Page not found."), nil
}

// settingsForm is a server as the page sends it.
type settingsForm struct {
	Slot string `json:"slot"`
	service
}

func (a *Admin) page(viewer httproute.Viewer) *pluginv1.HandleHTTPResponse {
	// Silo's web interface is dark whatever the system prefers.
	theme := "dark"
	if viewer.Theme == "light" {
		theme = "light"
	}
	page := strings.NewReplacer("{{nonce}}", rand.Text(), "{{theme}}", theme).Replace(settingsPage)
	return &pluginv1.HandleHTTPResponse{
		StatusCode: http.StatusOK, Body: []byte(page),
		Headers: map[string]string{"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store"},
	}
}

// shownServer is a server as the page shows it. The API key never leaves the
// plugin.
type shownServer struct {
	Slot     string  `json:"slot"`
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	Is4K     bool    `json:"is_4k"`
	Saved    bool    `json:"saved"`
	Settings service `json:"settings"`
}

func (a *Admin) data() any {
	current := a.server.current()
	out := make([]shownServer, 0, len(slots))
	for _, in := range slots {
		shown := shownServer{Slot: in.key, Name: in.name, Kind: in.kind, Is4K: in.version == uhd, Settings: newService()}
		if saved := current[in.key]; saved != nil {
			shown.Saved, shown.Settings = true, *saved
		}
		shown.Settings.APIKey = ""
		out = append(out, shown)
	}
	return map[string]any{"servers": out}
}

// pick is a selectable value. Problem says why it does not suit.
type pick struct {
	Value   any    `json:"value"`
	Label   string `json:"label"`
	Problem string `json:"problem,omitempty"`
}

type choices struct {
	Server    string `json:"server"` // "Radarr 6.0.4"
	Folders   []pick `json:"folders"`
	Profiles  []pick `json:"profiles"`
	Tags      []pick `json:"tags"`
	Languages []pick `json:"languages"`
}

func (a *Admin) check(ctx context.Context, in slot, given service) *pluginv1.HandleHTTPResponse {
	given, wrong := a.withKey(in, given)
	if len(wrong) > 0 {
		return invalid(wrong)
	}
	found, wrong := load(ctx, in, given)
	if len(wrong) > 0 {
		return invalid(wrong)
	}
	return answer(http.StatusOK, found)
}

// withKey checks the address and fills in the saved API key when none was
// given. The saved key only ever goes to the address it was saved for.
func (a *Admin) withKey(in slot, given service) (service, map[string]string) {
	given.URL, given.APIKey = strings.TrimRight(strings.TrimSpace(given.URL), "/"), strings.TrimSpace(given.APIKey)
	if wrong := checkAddress(given.URL); wrong != "" {
		return given, map[string]string{"url": wrong}
	}
	saved := a.server.current()[in.key]
	switch {
	case given.APIKey != "":
	case saved == nil || saved.APIKey == "":
		return given, map[string]string{"api_key": "Enter the API key."}
	case saved.URL != given.URL:
		return given, map[string]string{"api_key": "Enter the API key again for the new address."}
	default:
		given.APIKey = saved.APIKey
	}
	return given, nil
}

// load asks the server what it is and what can be chosen on it.
func load(ctx context.Context, in slot, given service) (*choices, map[string]string) {
	client := arr.NewServiceClient(given.URL, given.APIKey)
	name := arr.KindLabel(in.kind)
	failed := func(err error) map[string]string {
		if status.Code(err) == codes.InvalidArgument { // another application, by name
			return map[string]string{"url": status.Convert(err).Message()}
		}
		logProblem(ctx, slog.LevelWarn, "a connection test failed", "server", in.key, "error", err)
		return map[string]string{"url": arr.UnavailableReason(name, err)}
	}
	kind, label, err := arr.DetectService(ctx, client)
	if err != nil {
		return nil, failed(err)
	}
	if kind != in.kind {
		return nil, map[string]string{"url": "This is " + arr.KindLabel(kind) + ", not " + name + "."}
	}
	out := &choices{Server: label, Folders: []pick{}, Profiles: []pick{}, Tags: []pick{}, Languages: []pick{}}
	folders, err := arr.ListRootFolders(ctx, client)
	if err != nil {
		return nil, failed(err)
	}
	for _, folder := range folders {
		one := pick{Value: folder.Path, Label: folder.Path}
		if !folder.Accessible {
			one.Label += " (" + name + " cannot access it)"
		}
		out.Folders = append(out.Folders, one)
	}
	var profiles []arr.QualityProfileResource
	if err := client.GetJSON(ctx, "/api/v3/qualityprofile", &profiles); err != nil {
		return nil, failed(err)
	}
	for _, profile := range profiles {
		out.Profiles = append(out.Profiles, pick{Value: profile.ID, Label: profile.Name, Problem: profile.Misfit(in.version == uhd)})
	}
	tags, err := arr.ListTags(ctx, client)
	if err != nil {
		return nil, failed(err)
	}
	for _, tag := range tags {
		out.Tags = append(out.Tags, pick{Value: tag.ID, Label: tag.Label})
	}
	if in.kind == "sonarr" {
		languages, err := arr.ListMetadataLanguages(ctx, client)
		if err != nil {
			return nil, failed(err)
		}
		for _, language := range languages {
			out.Languages = append(out.Languages, pick{Value: language.ID, Label: language.Name})
		}
	}
	return out, nil
}

// save checks the settings against the server itself, so a request does not
// have to find out what is wrong with them.
func (a *Admin) save(ctx context.Context, in slot, given service) *pluginv1.HandleHTTPResponse {
	a.saving.Lock()
	defer a.saving.Unlock()
	given, wrong := a.withKey(in, given)
	if len(wrong) > 0 {
		return invalid(wrong)
	}
	current := a.server.current()
	for _, other := range slots {
		if other.kind != in.kind || other.key == in.key {
			continue
		}
		saved := current[other.key]
		if in.version == uhd && !saved.complete() {
			return invalid(map[string]string{"url": "Set up " + other.name + " first."})
		}
		// One server holds a title once, so it cannot have it in two versions.
		if saved != nil && saved.address() == given.address() {
			return invalid(map[string]string{"url": "Already used for " + other.name + ". Standard and 4K need separate servers."})
		}
	}
	found, wrong := load(ctx, in, given)
	if len(wrong) > 0 {
		return invalid(wrong)
	}
	if wrong := given.check(in, found); len(wrong) > 0 {
		return invalid(wrong)
	}
	return a.store(ctx, in, &given)
}

// check compares the settings with what the server offers.
func (s *service) check(in slot, found *choices) map[string]string {
	wrong := map[string]string{}
	require := func(field string, value any, from []pick, missing string) {
		i := slices.IndexFunc(from, func(c pick) bool { return c.Value == value })
		switch {
		case i < 0:
			wrong[field] = missing
		case from[i].Problem != "" && in.version == uhd:
			wrong[field] = "This profile " + from[i].Problem + ". Choose one that allows 2160p."
		case from[i].Problem != "":
			wrong[field] = "This profile " + from[i].Problem + ". Choose one without 2160p, or people without 4K access could get 4K."
		}
	}
	require("root_folder", s.RootFolder, found.Folders, "Choose a root folder.")
	require("quality_profile_id", s.QualityProfileID, found.Profiles, "Choose a quality profile.")
	if s.AnimeEnabled {
		if s.AnimeRootFolder != "" {
			require("anime_root_folder", s.AnimeRootFolder, found.Folders, "Choose a folder from the list.")
		}
		if s.AnimeQualityProfileID != 0 {
			require("anime_quality_profile_id", s.AnimeQualityProfileID, found.Profiles, "Choose a profile from the list.")
		}
	}
	known := func(id int) bool { return slices.ContainsFunc(found.Tags, func(c pick) bool { return c.Value == id }) }
	s.Tags = slices.DeleteFunc(s.Tags, func(id int) bool { return !known(id) })
	s.AnimeTags = slices.DeleteFunc(s.AnimeTags, func(id int) bool { return !known(id) })
	if in.kind == "radarr" && !slices.Contains(minimumAvailabilities, s.MinimumAvailability) {
		wrong["minimum_availability"] = "Choose one from the list."
	}
	if in.kind == "sonarr" {
		if !arr.IsSeriesMonitorPolicy(s.Monitor) {
			wrong["monitor"] = "Choose one from the list."
		}
		if !slices.Contains(seriesTypes, s.SeriesType) {
			wrong["series_type"] = "Choose one from the list."
		}
		if s.MetadataLanguage != 0 && !slices.ContainsFunc(found.Languages, func(c pick) bool { return c.Value == s.MetadataLanguage }) {
			s.MetadataLanguage = 0 // Sonarr's own choice
		}
	}
	return wrong
}

func (a *Admin) remove(ctx context.Context, in slot) *pluginv1.HandleHTTPResponse {
	a.saving.Lock()
	defer a.saving.Unlock()
	current := a.server.current()
	if in.version == standard {
		for _, other := range slots {
			if other.kind == in.kind && other.version == uhd && current[other.key] != nil {
				return problem(http.StatusConflict, "Remove "+other.name+" first.")
			}
		}
	}
	return a.store(ctx, in, nil)
}

// store saves a server in Silo and uses it from now on. nil removes it.
func (a *Admin) store(ctx context.Context, in slot, saved *service) *pluginv1.HandleHTTPResponse {
	value := map[string]any{}
	if saved != nil {
		var err error
		if value, err = saved.config(); err != nil {
			logProblem(ctx, slog.LevelError, "encoding the settings failed", "server", in.key, "error", err)
			return problem(http.StatusInternalServerError, "Could not save the settings. Try again.")
		}
	}
	config := a.config()
	if config == nil {
		return problem(http.StatusServiceUnavailable, "Silo has not connected to the plugin yet. Try again in a moment.")
	}
	if err := config.SetGlobalConfigEntry(ctx, in.key, value); err != nil {
		logProblem(ctx, slog.LevelError, "saving the settings failed", "server", in.key, "error", err)
		return problem(http.StatusBadGateway, "Silo could not save the settings. Try again.")
	}
	next := maps.Clone(a.server.current())
	delete(next, in.key)
	if saved != nil {
		next[in.key] = saved
	}
	a.server.settings.Store(&next)
	return answer(http.StatusOK, a.data())
}

func answer(code int32, body any) *pluginv1.HandleHTTPResponse {
	raw, err := json.Marshal(body)
	if err != nil {
		code, raw = http.StatusInternalServerError, []byte(`{"error":"The answer could not be written."}`)
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: code, Body: raw, Headers: map[string]string{
		"Content-Type": "application/json", "Cache-Control": "no-store",
	}}
}

func problem(code int32, message string) *pluginv1.HandleHTTPResponse {
	return answer(code, map[string]any{"error": message})
}

func invalid(fields map[string]string) *pluginv1.HandleHTTPResponse {
	return answer(http.StatusUnprocessableEntity, map[string]any{"fields": fields})
}
