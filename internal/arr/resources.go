package arr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// ErrPreflight marks failures before the first upstream write.
var ErrPreflight = errors.New("could not validate the order")

func preflightError(err error) error {
	return fmt.Errorf("%w: %w", ErrPreflight, err)
}

// TemporaryServiceError identifies errors safe to retry on a read. A write
// with the same error may already have reached the service.
func TemporaryServiceError(err error) bool {
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return status.StatusCode == http.StatusRequestTimeout || status.StatusCode == http.StatusTooManyRequests || status.StatusCode >= 500
	}
	_, transport := errors.AsType[*url.Error](err)
	return transport
}

type RootFolderResource struct {
	Path       string `json:"path"`
	FreeSpace  int64  `json:"freeSpace"`
	TotalSpace int64  `json:"totalSpace"`
	Accessible bool   `json:"accessible"`
}

type QualityProfileResource struct {
	ID    int           `json:"id"`
	Name  string        `json:"name"`
	Items []qualityItem `json:"items"`
}

type qualityItem struct {
	Allowed bool          `json:"allowed"`
	Items   []qualityItem `json:"items"`
	Quality struct {
		Resolution int `json:"resolution"`
	} `json:"quality"`
}

// A profile supports every resolution tier advertised by enabled qualities.
// Ignore unclassified entries (e.g. DVD has resolution zero in Radarr).
// Keep old profiles selectable if no enabled quality has a known height.
func (p QualityProfileResource) supports(uhd bool) bool {
	known := false
	var allows func([]qualityItem) bool
	allows = func(items []qualityItem) bool {
		for _, item := range items {
			if !item.Allowed {
				continue
			}
			if len(item.Items) > 0 {
				if allows(item.Items) {
					return true
				}
				continue
			}
			height := item.Quality.Resolution
			if height <= 0 {
				continue
			}
			if uhd && height == 2160 || !uhd && height < 2160 {
				return true
			}
			known = true
		}
		return false
	}
	return allows(p.Items) || !known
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
// metadata in, Sonarr's preferred one first, or none for Sonarr v4. The admin
// form fills an empty choice with the first option, so a connection saved
// without a choice keeps Sonarr's own default.
func ListMetadataLanguages(ctx context.Context, client *httpclient.Client) ([]IntegrationLanguage, error) {
	preferred, ok, err := PreferredMetadataLanguage(ctx, client)
	if err != nil || !ok {
		return nil, err
	}
	var resources []LanguageResource
	if err := client.GetJSON(ctx, "/api/v3/language", &resources); err != nil {
		return nil, err
	}
	out := make([]IntegrationLanguage, 0, len(resources))
	for _, resource := range resources {
		// Any, Original and Unknown (ids 0 and below) are not languages a
		// series can be in; Sonarr's own add dialog leaves them out too.
		if resource.ID <= 0 {
			continue
		}
		language := IntegrationLanguage(resource)
		if resource.ID == preferred {
			out = append([]IntegrationLanguage{language}, out...)
		} else {
			out = append(out, language)
		}
	}
	return out, nil
}

func ListRootFolders(ctx context.Context, client *httpclient.Client) ([]IntegrationRootFolder, error) {
	var resources []RootFolderResource
	if err := client.GetJSON(ctx, "/api/v3/rootfolder", &resources); err != nil {
		return nil, err
	}
	out := make([]IntegrationRootFolder, 0, len(resources))
	for _, resource := range resources {
		out = append(out, IntegrationRootFolder{
			Path:       resource.Path,
			FreeSpace:  resource.FreeSpace,
			TotalSpace: resource.TotalSpace,
			Accessible: resource.Accessible,
		})
	}
	return out, nil
}

// ListQualityProfiles accepts an optional requested tier. Administrative
// configuration and locked profiles use the entire catalog.
func ListQualityProfiles(ctx context.Context, client *httpclient.Client, uhd *bool) ([]IntegrationQualityProfile, error) {
	var resources []QualityProfileResource
	if err := client.GetJSON(ctx, "/api/v3/qualityprofile", &resources); err != nil {
		return nil, err
	}
	out := make([]IntegrationQualityProfile, 0, len(resources))
	for _, resource := range resources {
		if uhd != nil && !resource.supports(*uhd) {
			continue
		}
		out = append(out, IntegrationQualityProfile{
			ID:   resource.ID,
			Name: resource.Name,
		})
	}
	return out, nil
}

func ListTags(ctx context.Context, client *httpclient.Client) ([]IntegrationTag, error) {
	var resources []TagResource
	if err := client.GetJSON(ctx, "/api/v3/tag", &resources); err != nil {
		return nil, err
	}
	out := make([]IntegrationTag, 0, len(resources))
	for _, resource := range resources {
		out = append(out, IntegrationTag{
			ID:    resource.ID,
			Label: resource.Label,
		})
	}
	return out, nil
}

// AcceptedWithoutResponse returns a FulfillmentResult marking the submission
// as accepted by the downstream integration but with no external id captured
// (typically a 201 with empty body when lookup recovery also fails).
func AcceptedWithoutResponse(kind string) FulfillmentResult {
	return FulfillmentResult{
		IntegrationKind: kind,
		ExternalStatus:  "accepted_without_response",
	}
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

// StatusFromQueueEvaluation translates a QueueEvaluation into the
// FulfillmentStatus shape shared by Radarr and Sonarr clients. A failed
// download fails the target only when the service will not search for another
// release (redownload is false); while it searches, the target stays queued.
func StatusFromQueueEvaluation(kind string, externalID int, evaluation QueueEvaluation, redownload bool) FulfillmentStatus {
	status := FulfillmentStatus{
		Status:          StatusQueued,
		IntegrationKind: kind,
		ExternalID:      strconv.Itoa(externalID),
		ExternalStatus:  evaluation.ExternalStatus,
		Message:         evaluation.Message,
	}
	switch evaluation.State {
	case QueueStateDownloading:
		status.Status = StatusDownloading
	case QueueStateFailed:
		if redownload {
			status.Message += "; " + KindLabel(kind) + " is looking for another release"
		} else {
			status.Status = StatusFailed
		}
	}
	return status
}

// statusFromQueue evaluates a target's queue items and, unless a download has
// failed, reports how far its downloads are. Only a failed download costs a
// further call, to ask whether the service will search for another release.
func statusFromQueue(ctx context.Context, client *httpclient.Client, kind string, externalID int, queues []QueueResource) FulfillmentStatus {
	evaluation := EvaluateQueue(queues)
	if evaluation.State == QueueStateFailed {
		return StatusFromQueueEvaluation(kind, externalID, evaluation, redownloadsFailed(ctx, client))
	}
	status := StatusFromQueueEvaluation(kind, externalID, evaluation, false)
	status.Progress = EvaluateProgress(queues)
	return status
}

// isNotFound reports whether err is a 404 from the service.
func isNotFound(err error) bool {
	var statusErr *httpclient.StatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
}

// removedStatus fails a target whose title the service no longer has: someone
// deleted it there after Silo sent it, and every later check would 404 the
// same way. Failing it lets an admin retry, which submits the title again, or
// close the request; skipping it would leave the target queued forever.
func removedStatus(kind string, externalID int, item string) FulfillmentStatus {
	return FulfillmentStatus{
		Status:          StatusFailed,
		IntegrationKind: kind,
		ExternalID:      strconv.Itoa(externalID),
		ExternalStatus:  "not_found",
		Message:         item + " no longer present in " + KindLabel(kind),
	}
}
