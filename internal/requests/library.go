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

// count returns how many of a part's episodes are there, and how many are
// missing: those that aired, or all of them while none has. A movie counts as
// one. For a whole series it also lists the regular seasons with files.
func (s shelf) count(p partKey, any bool) (have, missing int, seasons []int) {
	if s.facts == nil {
		return 0, 0, nil
	}
	if p.mediaType == movie {
		if fits(s.facts.GetFiles(), p.version, any) {
			return 1, 0, nil
		}
		return 0, 1, nil
	}
	aired, upcoming := 0, 0
	for _, season := range s.facts.GetSeasons() {
		if p.season == arr.WholeTitle && season.GetNumber() <= 0 || p.season != arr.WholeTitle && int(season.GetNumber()) != p.season {
			continue
		}
		before := have
		for _, episode := range season.GetEpisodes() {
			there := fits(episode.GetFiles(), p.version, any)
			if there {
				have++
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
		if p.season == arr.WholeTitle && have > before {
			seasons = append(seasons, int(season.GetNumber()))
		}
	}
	if aired == 0 {
		missing = upcoming // an early file does not make the season
	}
	return have, missing, seasons
}

// complete reports whether every aired episode of the part is there.
func (s shelf) complete(p partKey, any bool) bool {
	have, missing, _ := s.count(p, any)
	return have > 0 && missing == 0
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
