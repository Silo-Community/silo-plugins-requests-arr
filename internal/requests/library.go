package requests

import (
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

// tallest is the height of the largest picture that is not 4K. A wide film is
// cropped, so a 4K file can have far fewer than 2160 lines.
const tallest = 1440

// shelf is what a library holds of one title.
type shelf struct {
	facts *pluginv1.LibraryTitleFacts
	today string // YYYY-MM-DD
}

func newShelf(facts *pluginv1.LibraryTitleFacts, now time.Time) shelf {
	return shelf{facts: facts, today: now.UTC().Format(time.DateOnly)}
}

// fits reports whether one of the files is the version. A file of unknown
// height counts as Standard. any accepts a 4K file for Standard.
func fits(files []*pluginv1.LibraryFileFacts, version string, any bool) bool {
	for _, file := range files {
		is4K := file.GetHeight() > tallest
		if version == uhd && is4K || version == standard && (any || !is4K) {
			return true
		}
	}
	return false
}

// coverage counts files of the requested version. A movie counts as one.
type coverage struct {
	have    int
	aired   int   // aired episodes with files
	seasons []int // regular seasons with files, for a whole series
	arrived bool
}

// The profile may omit entire seasons. Early files must not make up for
// inaccessible episodes that have already aired.
func (c coverage) visibleIn(seen coverage) bool {
	if c.aired > 0 {
		return seen.arrived && seen.aired >= c.aired
	}
	return seen.arrived && seen.have >= c.have
}

func (s shelf) count(p partKey, any bool, unit *arr.Unit) (c coverage) {
	if p.mediaType == movie {
		if fits(s.facts.GetFiles(), p.version, any) {
			return coverage{have: 1, arrived: true}
		}
		return c
	}
	aired, missing, upcoming := 0, 0, 0
	for _, season := range s.facts.GetSeasons() {
		if p.season == arr.WholeTitle && season.GetNumber() <= 0 || p.season != arr.WholeTitle && int(season.GetNumber()) != p.season {
			continue
		}
		before := c.have
		for _, episode := range season.GetEpisodes() {
			there := fits(episode.GetFiles(), p.version, any)
			if there {
				c.have++
			}
			switch date := episode.GetAirDate(); {
			case date == "":
			case date > s.today:
				if !there {
					upcoming++
				}
			default:
				aired++
				if !there {
					missing++
				}
			}
		}
		if p.season == arr.WholeTitle && c.have > before {
			c.seasons = append(c.seasons, int(season.GetNumber()))
		}
	}
	c.aired = aired - missing
	if aired == 0 {
		missing = upcoming // an early file does not make the season
	}
	// Sonarr can count a double episode as one. Even then, a whole series
	// must wait for Silo to have metadata for all its aired seasons.
	if p.season != arr.WholeTitle || !s.facts.GetEpisodeMetadataIncomplete() {
		c.arrived = c.have > 0 && (missing == 0 || unit != nil && unit.State == arr.OnDisk && c.have >= unit.Files)
	}
	return c
}

// complete reports whether every aired episode of the part is there.
func (s shelf) complete(p partKey, any bool) bool {
	return s.count(p, any, nil).arrived
}

// whole reports whether every episode of a season is there, also those that
// air later. count is how many Silo knew of when it was requested.
func (s shelf) whole(p partKey, any bool, count int) bool {
	have, known := 0, 0
	for _, season := range s.facts.GetSeasons() {
		if int(season.GetNumber()) != p.season {
			continue
		}
		for _, episode := range season.GetEpisodes() {
			known++
			if fits(episode.GetFiles(), p.version, any) {
				have++
			}
		}
	}
	return have > 0 && have >= max(known, count)
}

// seasonDetails describe the seasons as Silo numbers them, for a download
// service that numbers them differently. Only a series that is in the library
// has them; for others there is what came with the request.
func (s shelf) seasonDetails() []arr.SeasonDetail {
	var out []arr.SeasonDetail
	for _, season := range s.facts.GetSeasons() {
		detail := arr.SeasonDetail{Number: int(season.GetNumber()), EpisodeCount: len(season.GetEpisodes())}
		for _, episode := range season.GetEpisodes() {
			if date := episode.GetAirDate(); date != "" && (detail.FirstAirDate == "" || date < detail.FirstAirDate) {
				detail.FirstAirDate = date
			}
			detail.LastAirDate = max(detail.LastAirDate, episode.GetAirDate())
		}
		out = append(out, detail)
	}
	return out
}
