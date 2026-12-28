package arr

import (
	"cmp"
	"context"
	"slices"
	"time"
)

// Silo numbers seasons as TMDB does and Sonarr as TheTVDB does, and the two
// split some series differently. An order must never fetch another season than
// the one asked for, so a season is found in this order:
//
//  1. By its first air date. This is the only way that needs nothing else.
//  2. By its place. The season before it is found first; what Sonarr lists
//     right after that one is the season. A first season is Sonarr's first.
//  3. By its number, when Silo does not know the season before it or cannot
//     find it either.
//
// The last two are dropped when a season Silo has a date for already covers
// what they point to, or when the dates of the two sides contradict them (see
// fits). The season then counts as not listed yet, and the next look tries
// again.
//
// A missing date alone therefore does not hold up an old series: its season is
// taken by place or number as long as no other season is known to be there.

const (
	// countSlack is how many episodes the two sides can differ by for one and
	// the same season. One counts a long finale as two, or a pilot as a special.
	countSlack = 2
	// dateSlack is how far apart they can date one and the same premiere.
	dateSlack = 14 * 24 * time.Hour
	// longBreak is a pause after which episodes count as another season's.
	longBreak = 45 * 24 * time.Hour
	// Sonarr lists episodes before they air. Once this much time has passed
	// since the last one, no more are expected: a second half can take most of a
	// year, while one or two missing episodes are likely a different count.
	halfWait = 365 * 24 * time.Hour
	tailWait = 60 * 24 * time.Hour
)

// premiere is the season's first air date, if Silo knows it.
func (d SeasonDetail) premiere() (time.Time, bool) {
	first, err := time.Parse(time.DateOnly, d.FirstAirDate)
	return first, err == nil
}

// placesLater reports a season request that is matched against the episodes
// Sonarr lists. Until then nothing may be monitored.
func (o Order) placesLater() bool { return len(o.Seasons) > 0 && len(o.SeasonDetails) > 0 }

// run is a stretch of a seasonFinder's episodes, from included and to not. It
// is empty for a season that Sonarr lists without episodes.
type run struct{ season, from, to int }

// seasonFinder finds the regular seasons Silo knows among those of Sonarr.
type seasonFinder struct {
	known    map[int]SeasonDetail
	seasons  []int             // Sonarr's, in order
	episodes []episodeResource // Sonarr's, by season and number
	starts   map[int]int       // where a season starts, for those found by date
	found    map[int]run
	now      time.Time
	ended    bool // the series gets no more episodes
}

// newSeasonFinder reads the episodes Sonarr lists. Without any details of the
// seasons there is nothing to compare them with, and only numbers count.
func (c *OrderClient) newSeasonFinder(ctx context.Context, o Order, series seriesEntry, reader *episodeReader) (*seasonFinder, error) {
	f := &seasonFinder{known: map[int]SeasonDetail{}, starts: map[int]int{}, found: map[int]run{}, now: c.now(), ended: series.Status == "ended"}
	for _, season := range series.Seasons {
		f.seasons = append(f.seasons, season.SeasonNumber)
	}
	slices.Sort(f.seasons)
	for _, d := range o.SeasonDetails {
		if d.Number > 0 {
			f.known[d.Number] = d
		}
	}
	if len(f.known) == 0 {
		return f, nil
	}
	for _, number := range f.seasons {
		if number <= 0 {
			continue
		}
		episodes, err := reader.season(ctx, number)
		if err != nil {
			return nil, err
		}
		f.episodes = append(f.episodes, episodes...)
	}
	slices.SortStableFunc(f.episodes, func(a, b episodeResource) int {
		return cmp.Or(cmp.Compare(a.SeasonNumber, b.SeasonNumber), cmp.Compare(a.EpisodeNumber, b.EpisodeNumber))
	})
	aired := inAirDateOrder(f.episodes)
	for number, d := range f.known {
		first, ok := d.premiere()
		if !ok {
			continue
		}
		if i := premiereIndex(aired, first); i >= 0 {
			f.starts[number] = slices.IndexFunc(f.episodes, func(e episodeResource) bool { return e.ID == aired[i].ID })
		}
	}
	return f, nil
}

// locate returns where a requested season is, or nil when Sonarr does not list
// it or it is not clear which one it is.
func (f *seasonFinder) locate(number int) *SeasonNote {
	if number <= 0 || len(f.known) == 0 {
		// The specials are season 0 on both sides.
		if !slices.Contains(f.seasons, number) {
			return nil
		}
		return &SeasonNote{In: []int{number}}
	}
	r, ok := f.find(number)
	if !ok {
		return nil
	}
	if r.from == r.to {
		return &SeasonNote{In: []int{r.season}}
	}
	out := &SeasonNote{Short: f.short(number, r)}
	whole := true
	for i := r.from; i < r.to; i++ {
		in := f.episodes[i].SeasonNumber
		if !slices.Contains(out.In, in) {
			from, to := f.bounds(in)
			out.In, whole = append(out.In, in), whole && r.from <= from && to <= r.to
		}
		out.Episodes = append(out.Episodes, f.episodes[i].ID)
	}
	if whole {
		out.Episodes = nil
	}
	slices.Sort(out.Episodes)
	return out
}

func (f *seasonFinder) find(number int) (run, bool) {
	r, done := f.found[number]
	if !done {
		r = f.search(number)
		f.found[number] = r
	}
	return r, r.season != 0
}

func (f *seasonFinder) search(number int) run {
	if from, ok := f.starts[number]; ok {
		return run{f.episodes[from].SeasonNumber, from, f.end(number, from)}
	}
	season, sure := f.byPlace(number)
	if season == 0 || f.taken(number, season) || !f.fits(number, season, sure) {
		return run{}
	}
	from, to := f.bounds(season)
	if from < to {
		to = max(to, f.end(number, from))
	}
	return run{season, from, to}
}

// byPlace returns the Sonarr season that is where a season is in Silo, or 0.
// sure reports that the season before it leads there and not just the number.
func (f *seasonFinder) byPlace(number int) (season int, sure bool) {
	if number == 1 {
		return f.listed(1), true
	}
	d, ok := f.known[number-1]
	before := run{}
	if ok {
		before, ok = f.find(number - 1)
	}
	if !ok || before.from == before.to {
		return f.listed(number), false
	}
	last := f.episodes[before.to-1].SeasonNumber
	if _, end := f.bounds(last); end-before.to <= countSlack {
		return f.after(last), d.EpisodeCount > 0
	}
	// Sonarr's season goes on after the one before. The rest of it can be the
	// season, unless the one after it shows that the numbers agree again.
	if f.startsNext(number+1, number) {
		return f.listed(number), true
	}
	return 0, false
}

// taken reports whether another season that has a date covers any of Sonarr's.
func (f *seasonFinder) taken(number, season int) bool {
	from, to := f.bounds(season)
	for other, start := range f.starts {
		if other != number && start < to && f.end(other, start) > from {
			return true
		}
	}
	return false
}

// fits compares the dates of a season that was found by place or number.
// Without a date in Sonarr they say nothing against it.
func (f *seasonFinder) fits(number, season int, sure bool) bool {
	listed, ok := f.aired(season)
	if !ok {
		return true
	}
	wanted, ok := f.known[number].premiere()
	if !ok {
		// It cannot have started before an earlier season or after a later one.
		for other, d := range f.known {
			if at, ok := d.premiere(); ok && (other < number && listed.Before(at.Add(-dateSlack)) || other > number && listed.After(at.Add(dateSlack))) {
				return false
			}
		}
		return true
	}
	switch gap := listed.Sub(wanted); {
	case gap.Abs() <= dateSlack:
		return true
	case !sure:
		return false
	case gap > 0:
		return true // put off since Silo learned the date
	}
	// Sonarr's aired well before the date Silo has. It is the same one only if
	// neither side has room for another: the season after it follows in both, or
	// it is the latest that aired in both.
	if f.startsNext(number+1, season) {
		return true
	}
	for other, d := range f.known {
		if at, ok := d.premiere(); ok && other > number && !at.After(f.now) {
			return false
		}
	}
	next, ok := f.aired(f.after(season))
	return !wanted.After(f.now) && (!ok || next.After(f.now))
}

// aired returns when a Sonarr season started or will start, if it says so.
func (f *seasonFinder) aired(season int) (time.Time, bool) {
	first := ""
	from, to := f.bounds(season)
	for _, e := range f.episodes[from:to] {
		if e.AirDate != "" && (first == "" || e.AirDate < first) {
			first = e.AirDate
		}
	}
	at, err := time.Parse(time.DateOnly, first)
	return at, err == nil
}

// end returns where a season that starts at from ends.
func (f *seasonFinder) end(number, from int) int {
	d := f.known[number]
	stop := len(f.episodes)
	for other, start := range f.starts {
		if other != number && start > from {
			stop = min(stop, start)
		}
	}
	to := from + 1
	for ; to < stop; to++ {
		left := d.EpisodeCount - (to - from)
		if f.episodes[to].SeasonNumber != f.episodes[to-1].SeasonNumber {
			if !f.spans(d, left, f.episodes[to]) {
				break
			}
		} else if d.EpisodeCount > 0 && left <= 0 && !f.goesOn(number, from, to) {
			break
		}
	}
	return min(to, stop)
}

// spans reports whether a season that misses left episodes clearly goes on in
// Sonarr's next one, which starts with next. One or two missing episodes are
// no sign of that, unless Silo's own last date is in there.
func (f *seasonFinder) spans(d SeasonDetail, left int, next episodeResource) bool {
	return next.AirDate != "" && (left > countSlack || left > 0 && next.AirDate <= d.LastAirDate)
}

// goesOn reports whether the episode at index to still belongs to a season
// whose count is used up. Silo often knows only the first episodes of a season
// that is announced or airing. It belongs to it when the season began with
// Sonarr's, and Silo's next one starts after Sonarr's or is not known and
// there was no long break.
func (f *seasonFinder) goesOn(number, from, to int) bool {
	begin, end := f.bounds(f.episodes[from].SeasonNumber)
	if from != begin || to >= end {
		return false
	}
	if next, ok := f.starts[number+1]; ok {
		return next >= end
	}
	for other := range f.known {
		if other > number {
			return false
		}
	}
	before, err1 := time.Parse(time.DateOnly, f.episodes[to-1].AirDate)
	at, err2 := time.Parse(time.DateOnly, f.episodes[to].AirDate)
	return err1 != nil || err2 != nil || at.Sub(before) <= longBreak
}

// short reports whether Sonarr can still list episodes of the season that would
// have to be placed.
func (f *seasonFinder) short(number int, r run) bool {
	count := f.known[number].EpisodeCount
	missing := count - (r.to - r.from)
	if f.ended || count > 0 && missing <= 0 {
		return false
	}
	if r.to < len(f.episodes) && f.episodes[r.to].AirDate != "" {
		return false // Sonarr has gone on to something else
	}
	begin, _ := f.bounds(f.episodes[r.to-1].SeasonNumber)
	if r.from <= begin && missing <= countSlack {
		return false // Sonarr monitors what it adds to a season that is monitored
	}
	last := ""
	for _, e := range f.episodes[r.from:r.to] {
		last = max(last, e.AirDate)
	}
	at, err := time.Parse(time.DateOnly, last)
	wait := tailWait
	if missing > countSlack {
		wait = halfWait
	}
	return err == nil && f.now.Before(at.Add(wait))
}

// bounds returns where the episodes of a Sonarr season start and end.
func (f *seasonFinder) bounds(season int) (from, to int) {
	from = len(f.episodes)
	for i, e := range f.episodes {
		if e.SeasonNumber == season {
			from, to = min(from, i), i+1
		}
	}
	return from, max(from, to)
}

// listed returns season if Sonarr lists it, and otherwise 0.
func (f *seasonFinder) listed(season int) int {
	if slices.Contains(f.seasons, season) {
		return season
	}
	return 0
}

// after returns the season Sonarr lists after this one, or 0.
func (f *seasonFinder) after(season int) int {
	i := slices.IndexFunc(f.seasons, func(n int) bool { return n > season })
	if i < 0 {
		return 0
	}
	return f.seasons[i]
}

// startsNext reports whether a season's date is at the start of the Sonarr
// season after the given one.
func (f *seasonFinder) startsNext(number, season int) bool {
	start, ok := f.starts[number]
	from, to := f.bounds(f.after(season))
	return ok && start >= from && start < to && start-from <= countSlack
}

// inAirDateOrder returns the regular episodes that have an air date, sorted.
func inAirDateOrder(episodes []episodeResource) []episodeResource {
	var aired []episodeResource
	for _, e := range episodes {
		if e.SeasonNumber > 0 && e.AirDate != "" {
			aired = append(aired, e)
		}
	}
	slices.SortFunc(aired, func(a, b episodeResource) int {
		return cmp.Or(cmp.Compare(a.AirDate, b.AirDate), cmp.Compare(a.SeasonNumber, b.SeasonNumber),
			cmp.Compare(a.EpisodeNumber, b.EpisodeNumber))
	})
	return aired
}

// Prefer an exact date. A time zone can move the premiere by one day,
// but the previous day's finale must not start a new season request.
func premiereIndex(aired []episodeResource, first time.Time) int {
	for _, offset := range []int{0, 1, -1} {
		date := first.AddDate(0, 0, offset).Format(time.DateOnly)
		i, found := slices.BinarySearchFunc(aired, date, func(e episodeResource, date string) int {
			return cmp.Compare(e.AirDate, date)
		})
		if found && (offset >= 0 || aired[i].EpisodeNumber == 1) {
			return i
		}
	}
	return -1
}
