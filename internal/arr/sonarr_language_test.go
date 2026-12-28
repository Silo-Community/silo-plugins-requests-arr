package arr

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// sonarrV5Languages answers Sonarr v5's language list: the placeholder Any and
// Unknown entries come first, as Sonarr lists them.
const sonarrV5Languages = `[{"id":-1,"name":"Any"},{"id":0,"name":"Unknown"},{"id":1,"name":"English"},{"id":4,"name":"German"},{"id":8,"name":"Japanese"}]`

// fakeSonarrV5 is a Sonarr v5 that adds a new series. It records the raw add
// body and how often the metadata settings were read.
type fakeSonarrV5 struct {
	t        *testing.T
	settings string // GET /api/v5/settings/metadata body; "" answers 500
	posted   map[string]any
	reads    int
}

func (f *fakeSonarrV5) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/v5/settings/metadata":
		f.reads++
		if f.settings == "" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(f.settings))
	case r.URL.Path == "/api/v3/language":
		_, _ = w.Write([]byte(sonarrV5Languages))
	case r.URL.Path == "/api/v3/qualityprofile":
		_, _ = w.Write([]byte(`[{"id":3,"name":"HD-1080p"}]`))
	case r.URL.Path == "/api/v3/series" && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(`[]`))
	case r.URL.Path == "/api/v3/series/lookup":
		if got := r.URL.Query().Get("language"); got != "" {
			f.t.Errorf("lookup language = %q, want none: Sonarr rejects languages it has no ISO code for", got)
		}
		_, _ = w.Write([]byte(`[{"title":"Game of Thrones","tvdbId":121361,"titleSlug":"game-of-thrones"}]`))
	case r.URL.Path == "/api/v3/series" && r.Method == http.MethodPost:
		if err := json.NewDecoder(r.Body).Decode(&f.posted); err != nil {
			f.t.Errorf("decode posted series: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":24,"tvdbId":121361}`))
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
	}
}

func addSeries(t *testing.T, handler http.Handler, language int) error {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	client := NewOrderClient("sonarr", Instance{
		URL: server.URL, APIKey: "sonarr-key", RootFolder: "/tv",
		QualityProfileID: 3, MetadataLanguage: language, Monitor: DefaultSeriesMonitorPolicy,
	}, time.Now)
	_, write, err := client.Plan(t.Context(), Order{TVDBID: 121361}, &OrderNote{})
	if err != nil {
		return err
	}
	if write == nil || write.Name != WriteAdd {
		t.Fatal("expected a series add")
	}
	return write.Do(t.Context())
}

// Sonarr v5 adds a series through the v3 API in English unless told
// otherwise, so the plugin names the connection's language, or else Sonarr's
// preferred one.
func TestAddSeriesSendsMetadataLanguageOnSonarrV5(t *testing.T) {
	cases := []struct {
		name      string
		language  int
		wantID    float64
		wantReads int
	}{
		{"preferred language", 0, 4, 1},
		{"connection language", 8, 8, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSonarrV5{t: t, settings: `{"preferredMetadataLanguage":4}`}
			if err := addSeries(t, f, tc.language); err != nil {
				t.Fatalf("addSeries: %v", err)
			}
			language, _ := f.posted["language"].(map[string]any)
			if language["id"] != tc.wantID {
				t.Fatalf("posted language = %v, want id %v", f.posted["language"], tc.wantID)
			}
			if f.reads != tc.wantReads {
				t.Fatalf("metadata settings read %d times, want %d", f.reads, tc.wantReads)
			}
		})
	}
}

// A preference Sonarr cannot report must not quietly add the series in
// English: the submission fails and Silo retries it.
func TestAddSeriesFailsWhenPreferredLanguageUnreadable(t *testing.T) {
	f := &fakeSonarrV5{t: t}
	err := addSeries(t, f, 0)
	if err == nil || !strings.Contains(err.Error(), "preferred metadata language") {
		t.Fatalf("error = %v, want the preferred language read to fail", err)
	}
	if f.posted != nil {
		t.Fatalf("posted %v, want nothing added", f.posted)
	}
}

// Sonarr v4 has no per-series language, so the add carries none.
func TestAddSeriesSendsNoLanguageOnSonarrV4(t *testing.T) {
	f := &fakeSonarrV5{t: t}
	if err := addSeries(t, sonarrV4(f.ServeHTTP), 0); err != nil {
		t.Fatalf("addSeries: %v", err)
	}
	if _, ok := f.posted["language"]; ok {
		t.Fatalf("posted language %v to Sonarr v4, want none", f.posted["language"])
	}
}

func TestListMetadataLanguages(t *testing.T) {
	list := func(t *testing.T, handler http.Handler) []LanguageResource {
		t.Helper()
		server := httptest.NewServer(handler)
		defer server.Close()
		options, err := ListMetadataLanguages(t.Context(), NewServiceClient(server.URL, "sonarr-key"))
		if err != nil {
			t.Fatal(err)
		}
		return options
	}

	t.Run("v5", func(t *testing.T) {
		// Sonarr's preferred language comes first. Any and Unknown are left out.
		got := list(t, &fakeSonarrV5{t: t, settings: `{"preferredMetadataLanguage":4}`})
		want := []LanguageResource{{4, "German"}, {1, "English"}, {8, "Japanese"}}
		if len(got) != len(want) {
			t.Fatalf("languages = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("languages = %+v, want %+v", got, want)
			}
		}
	})
	t.Run("v4", func(t *testing.T) {
		f := &fakeSonarrV5{t: t}
		if got := list(t, sonarrV4(f.ServeHTTP)); len(got) != 0 {
			t.Fatalf("languages = %+v, want none from Sonarr v4", got)
		}
	})
}

// sonarrV4 serves a Sonarr v4 fake: like Sonarr v4, it answers 404 for the v5
// API it does not have and passes every other request to handler.
func sonarrV4(handler http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v5/") {
			http.NotFound(w, r)
			return
		}
		handler(w, r)
	})
}
