package arr

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

var ErrChoiceConflict = errors.New("existing title has different request settings")

func (in Instance) matchesChoices(profile int, folder string) bool {
	if in.RequireProfile && (in.QualityProfileID == nil || *in.QualityProfileID != profile) {
		return false
	}
	return !in.RequireFolder || (folder != "" && strings.TrimRight(folder, "/\\") == strings.TrimRight(in.RootFolder, "/\\"))
}

// RecoverOrder looks up a lost submission without updating monitoring or
// reissuing a search. A matching title alone cannot confirm a season order.
func RecoverOrder(ctx context.Context, r Request, in Instance) (string, error) {
	client := httpclient.New(in.BaseURL, in.APIKeyRef, nil)
	if in.QualityProfileID == nil {
		return "", nil
	}
	switch r.MediaType {
	case MediaTypeMovie:
		m, found, err := NewRadarrClient(nil).findMovieByTMDBID(ctx, client, r.TMDBID)
		if err != nil || !found || m.QualityProfileID != *in.QualityProfileID || !m.Monitored || !in.matchesChoices(m.QualityProfileID, m.RootFolderPath) {
			return "", err
		}
		return strconv.Itoa(m.ID), nil
	case MediaTypeSeries:
		if r.TVDBID == nil {
			return "", nil
		}
		s, found, err := NewSonarrClient(nil).findSeriesByTVDBID(ctx, client, *r.TVDBID)
		if err != nil || !found || s.QualityProfileID != *in.QualityProfileID || !in.matchesChoices(s.QualityProfileID, s.RootFolderPath) {
			return "", err
		}
		if ok, err := seriesMonitoringConfirmed(ctx, client, s, r, in); !ok || err != nil {
			return "", err
		}
		return strconv.Itoa(s.ID), nil
	}
	return "", nil
}

func seriesMonitoringConfirmed(ctx context.Context, client *httpclient.Client, s seriesResource, r Request, in Instance) (bool, error) {
	if !s.Monitored || s.AddOptions != nil {
		return false, nil
	}
	policy := StringOption(in.Options, "monitor", DefaultSeriesMonitorPolicy)
	if len(r.Seasons) == 0 && monitorsNewSeasons(policy) && s.MonitorNewItems == "none" {
		return false, nil
	}
	selection, episodes, err := seriesScope(ctx, client, s.ID, s.Seasons, r, policy, s.Status)
	if err != nil {
		return false, err
	}
	for _, e := range episodes {
		if !e.Monitored && !e.HasFile {
			return false, nil
		}
	}
	for n := range selection.future {
		if !slices.ContainsFunc(s.Seasons, func(v seasonResource) bool { return v.SeasonNumber == n && v.Monitored }) {
			return false, nil
		}
	}
	for _, n := range selection.whole {
		if !slices.ContainsFunc(s.Seasons, func(v seasonResource) bool { return v.SeasonNumber == n && (v.Monitored || v.Statistics.complete()) }) {
			return false, nil
		}
	}

	return true, nil
}
