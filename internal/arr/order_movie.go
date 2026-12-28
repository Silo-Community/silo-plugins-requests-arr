package arr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

type movieResource struct {
	ID                  int             `json:"id,omitempty"`
	Title               string          `json:"title,omitempty"`
	TMDBID              int             `json:"tmdbId,omitempty"`
	Year                int             `json:"year,omitempty"`
	TitleSlug           string          `json:"titleSlug,omitempty"`
	QualityProfileID    int             `json:"qualityProfileId,omitempty"`
	RootFolderPath      string          `json:"rootFolderPath,omitempty"`
	Monitored           bool            `json:"monitored"`
	MinimumAvailability string          `json:"minimumAvailability,omitempty"`
	Tags                []int           `json:"tags,omitempty"`
	AddOptions          addMovieOptions `json:"addOptions,omitempty"`
}

type addMovieOptions struct {
	SearchForMovie bool   `json:"searchForMovie"`
	Monitor        string `json:"monitor,omitempty"`
}

// movieEntry is what an order reads of a movie in Radarr.
type movieEntry struct {
	ID                  int        `json:"id"`
	TMDBID              int        `json:"tmdbId"`
	QualityProfileID    int        `json:"qualityProfileId"`
	Monitored           bool       `json:"monitored"`
	HasFile             bool       `json:"hasFile"`
	IsAvailable         bool       `json:"isAvailable"`
	MinimumAvailability string     `json:"minimumAvailability"`
	InCinemas           *time.Time `json:"inCinemas"`
	DigitalRelease      *time.Time `json:"digitalRelease"`
	PhysicalRelease     *time.Time `json:"physicalRelease"`
	MovieFile           *struct {
		Quality struct {
			Quality struct {
				Resolution int `json:"resolution"`
			} `json:"quality"`
		} `json:"quality"`
	} `json:"movieFile"`
}

// lookedUpTitle is what tells anime from other titles in a lookup.
type lookedUpTitle struct {
	Genres           []string `json:"genres"`
	OriginalLanguage *struct {
		Name string `json:"name"`
	} `json:"originalLanguage"`
}

// anime falls back to the provider's genres and language for older requests.
func (t lookedUpTitle) anime(host *bool) bool {
	if host != nil {
		return *host
	}
	has := func(genre string) bool {
		return slices.ContainsFunc(t.Genres, func(g string) bool { return strings.EqualFold(g, genre) })
	}
	return has("Anime") || has("Animation") && t.OriginalLanguage != nil && strings.EqualFold(t.OriginalLanguage.Name, "Japanese")
}

func (c *OrderClient) planMovie(ctx context.Context, o Order, note *OrderNote) (Report, *Write, error) {
	movies, err := get[[]movieEntry](ctx, c, "/api/v3/movie?tmdbId="+strconv.Itoa(o.TMDBID))
	if err != nil {
		return Report{}, nil, err
	}
	i := slices.IndexFunc(movies, func(m movieEntry) bool { return m.ID > 0 && m.TMDBID == o.TMDBID })
	if i < 0 {
		if note.EntryID != 0 {
			return Report{Gone: true}, nil, nil
		}
		write, err := c.addMovie(ctx, o)
		return Report{Units: map[int]Unit{WholeTitle: {State: Pending}}}, write, err
	}
	movie := movies[i]
	note.EntryID = movie.ID
	switch note.Sent {
	case WriteAdd:
		// Radarr searches for what it adds when the add asks for it.
		note.Placed, note.Searched, note.SearchedAt = movie.Monitored, movie.Monitored && c.WantsSearch(), c.now()
		note.Sent = ""
	case WriteMonitor:
		note.Sent = "" // what it did shows in the entry
	}

	unit := Unit{Aired: 1}
	if movie.HasFile {
		resolution := 0
		if movie.MovieFile != nil {
			resolution = movie.MovieFile.Quality.Quality.Resolution
		}
		unit.UHD = resolution >= 2160
		if !o.UHD || unit.UHD || resolution == 0 {
			unit.State, unit.Files = OnDisk, 1
			note.Sent = ""
			return Report{Units: map[int]Unit{WholeTitle: unit}}, nil, nil
		}
		unit.OtherVersion = true
	}
	queue, err := get[[]QueueResource](ctx, c, "/api/v3/queue/details?movieId="+strconv.Itoa(movie.ID))
	if err != nil {
		return Report{}, nil, err
	}
	state, busy := c.queueState(ctx, note, queue)
	if busy {
		unit.State, unit.Progress = state.State, state.Progress
	} else {
		unit.State = Wanted
	}
	report := Report{Units: map[int]Unit{WholeTitle: unit}}
	set := func(state State) { unit.State = state; report.Units[WholeTitle] = unit }

	if !movie.Monitored {
		switch {
		case !c.in.MonitorMovies:
			// Nothing is searched for behind the administrator's back.
			if !busy {
				set(Parked)
			}
			return report, nil, nil
		case note.Placed:
			if !busy {
				set(Unmonitored)
			}
			return report, nil, nil
		}
		// The title was there without being wanted, for one because its file
		// was deleted.
		if err := c.checkProfile(ctx, movie.QualityProfileID, o.UHD, true); err != nil {
			return report, nil, err
		}
		return report, &Write{
			Name: WriteMonitor,
			do: func(ctx context.Context) error {
				return c.client.DoJSON(ctx, http.MethodPut, "/api/v3/movie/editor", map[string]any{"movieIds": []int{movie.ID}, "monitored": true}, nil)
			},
			finish: func(n *OrderNote) { n.Placed, n.Searched = true, false },
		}, nil
	}
	note.Placed = true

	// Radarr skips the search of an add before the release. One sent through
	// the API ignores the release date, so it waits until Radarr says so.
	if !movie.IsAvailable && !busy {
		unit.Next = movie.releaseDate()
		set(Unreleased)
		note.Searched, note.Sent = false, ""
		return report, nil, nil
	}
	write, err := c.searchMovie(ctx, o, note, movie, busy && state.State != Failed)
	return report, write, err
}

// addMovie prepares the add of a movie Radarr does not have.
func (c *OrderClient) addMovie(ctx context.Context, o Order) (*Write, error) {
	movie, err := get[struct {
		movieResource
		lookedUpTitle
	}](ctx, c, "/api/v3/movie/lookup/tmdb?tmdbId="+strconv.Itoa(o.TMDBID))
	if err != nil {
		// Radarr answers 404 or 500 with a message, depending on its version.
		if status, ok := errors.AsType[*httpclient.StatusError](err); ok && strings.Contains(status.Message, "was not found") {
			return nil, &BlockedError{Reason: "This movie could not be found. An administrator needs to check it.", Detail: "Radarr does not know this movie."}
		}
		return nil, err
	}
	if movie.TMDBID != 0 && movie.TMDBID != o.TMDBID {
		return nil, &BlockedError{Reason: "This movie could not be found. An administrator needs to check it.", Detail: fmt.Sprintf("Radarr returned a different movie for TMDB ID %d.", o.TMDBID)}
	}
	movie.TMDBID = o.TMDBID
	in := c.instanceFor(movie.anime(o.Anime))
	if err := c.checkSettings(in); err != nil {
		return nil, err
	}
	if err := c.checkProfile(ctx, in.QualityProfileID, o.UHD, false); err != nil {
		return nil, err
	}
	payload := movie.movieResource
	payload.ID = 0
	payload.RootFolderPath = in.RootFolder
	payload.QualityProfileID = in.QualityProfileID
	payload.Monitored = in.MonitorMovies
	payload.MinimumAvailability = in.MinimumAvailability
	payload.Tags = in.Tags
	payload.AddOptions = addMovieOptions{SearchForMovie: c.WantsSearch(), Monitor: "movieOnly"}
	return &Write{Name: WriteAdd, do: func(ctx context.Context) error {
		return c.client.PostJSON(ctx, "/api/v3/movie", payload, nil)
	}}, nil
}

// searchMovie prepares a search for a movie Radarr already had, unless one was
// sent, is running or is not wanted.
func (c *OrderClient) searchMovie(ctx context.Context, o Order, note *OrderNote, movie movieEntry, busy bool) (*Write, error) {
	if note.Searched {
		return nil, nil
	}
	if busy || !c.WantsSearch() {
		note.Searched, note.Sent = c.WantsSearch(), ""
		return nil, nil
	}
	commands, err := c.recentCommands(ctx, note)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(commands, func(cmd serviceCommand) bool {
		return strings.EqualFold(cmd.Name, "MoviesSearch") && slices.Contains(cmd.Body.MovieIDs, movie.ID)
	}) {
		note.Searched, note.SearchedAt, note.Sent = true, c.now(), ""
		return nil, nil
	}
	if err := c.checkProfile(ctx, movie.QualityProfileID, o.UHD, true); err != nil {
		return nil, err
	}
	return &Write{
		Name: WriteSearch,
		do: func(ctx context.Context) error {
			return c.client.PostJSON(ctx, "/api/v3/command", map[string]any{"name": "MoviesSearch", "movieIds": []int{movie.ID}}, nil)
		},
		finish: func(n *OrderNote) { n.Searched, n.SearchedAt = true, c.now() },
	}, nil
}

// releaseDate is when Radarr will start looking, as far as it knows.
func (m movieEntry) releaseDate() time.Time {
	if strings.EqualFold(m.MinimumAvailability, "inCinemas") && m.InCinemas != nil {
		return *m.InCinemas
	}
	var date time.Time
	for _, release := range []*time.Time{m.DigitalRelease, m.PhysicalRelease} {
		if release != nil && (date.IsZero() || release.Before(date)) {
			date = *release
		}
	}
	return date
}
