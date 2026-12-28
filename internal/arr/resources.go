package arr

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

type RootFolderResource struct {
	Path       string `json:"path"`
	Accessible bool   `json:"accessible"`
}

type QualityProfileResource struct {
	ID    int           `json:"id"`
	Name  string        `json:"name"`
	Items []qualityItem `json:"items"`
}

// qualityItem is one quality of a profile, or a group of them.
type qualityItem struct {
	Allowed bool          `json:"allowed"`
	Items   []qualityItem `json:"items"`
	Quality struct {
		// Resolution is 0 for a quality without one, such as DVD.
		Resolution int `json:"resolution"`
	} `json:"quality"`
}

type TagResource struct {
	ID    int    `json:"id"`
	Label string `json:"label"`
}

type LanguageResource struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// metadataSettingsResource is the part of Sonarr v5's
// GET /api/v5/settings/metadata the plugin reads.
type metadataSettingsResource struct {
	PreferredMetadataLanguage int `json:"preferredMetadataLanguage"`
}

// PreferredMetadataLanguage returns the language Sonarr adds a series' metadata
// in unless told otherwise. ok is false for Sonarr v4, which has no
// per-series metadata language and answers 404 for the v5 API.
func PreferredMetadataLanguage(ctx context.Context, client *httpclient.Client) (id int, ok bool, err error) {
	var settings metadataSettingsResource
	if err := client.GetJSON(ctx, "/api/v5/settings/metadata", &settings); err != nil {
		if isNotFound(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return settings.PreferredMetadataLanguage, true, nil
}

// ListMetadataLanguages returns the languages a Sonarr series can take its
// metadata in, Sonarr's preferred one first, or none for Sonarr v4.
func ListMetadataLanguages(ctx context.Context, client *httpclient.Client) ([]LanguageResource, error) {
	preferred, ok, err := PreferredMetadataLanguage(ctx, client)
	if err != nil || !ok {
		return nil, err
	}
	var resources []LanguageResource
	if err := client.GetJSON(ctx, "/api/v3/language", &resources); err != nil {
		return nil, err
	}
	out := make([]LanguageResource, 0, len(resources))
	for _, resource := range resources {
		// Any, Original and Unknown (ids 0 and below) are not languages a
		// series can be in; Sonarr's own add dialog leaves them out too.
		if resource.ID <= 0 {
			continue
		}
		if resource.ID == preferred {
			out = append([]LanguageResource{resource}, out...)
		} else {
			out = append(out, resource)
		}
	}
	return out, nil
}

func ListRootFolders(ctx context.Context, client *httpclient.Client) ([]RootFolderResource, error) {
	var folders []RootFolderResource
	err := client.GetJSON(ctx, "/api/v3/rootfolder", &folders)
	return folders, err
}

func ListQualityProfiles(ctx context.Context, client *httpclient.Client) ([]QualityProfileResource, error) {
	var profiles []QualityProfileResource
	err := client.GetJSON(ctx, "/api/v3/qualityprofile", &profiles)
	return profiles, err
}

func ListTags(ctx context.Context, client *httpclient.Client) ([]TagResource, error) {
	var tags []TagResource
	err := client.GetJSON(ctx, "/api/v3/tag", &tags)
	return tags, err
}

// downloadClientConfigResource is the part of GET /api/v3/config/downloadclient
// the plugin reads; Radarr and Sonarr serve the same shape.
type downloadClientConfigResource struct {
	// AutoRedownloadFailed is "Redownload Failed" under Failed Download
	// Handling: once a download fails, blocklist its release and search for
	// another. Both services default it on.
	AutoRedownloadFailed *bool `json:"autoRedownloadFailed"`
}

// redownloadsFailed reports whether the service searches for another release
// after a download fails. It assumes so when the setting cannot be read, so a
// transient error never fails a request the service may still recover.
func redownloadsFailed(ctx context.Context, client *httpclient.Client) bool {
	var config downloadClientConfigResource
	if err := client.GetJSON(ctx, "/api/v3/config/downloadclient", &config); err != nil {
		return true
	}
	return config.AutoRedownloadFailed == nil || *config.AutoRedownloadFailed
}

// isNotFound reports whether err is a 404 from the service.
func isNotFound(err error) bool {
	var statusErr *httpclient.StatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
}
