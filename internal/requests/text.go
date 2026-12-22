package requests

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

// requested is what a new part shows until a service was asked. It waits, so
// Silo checks the person's access once more when the order goes out.
var requested = view{Phase: waiting, Label: "Requested"}

// describe puts a service's answer into words. searches is whether the
// settings search for what is added.
func describe(unit arr.Unit, searches, isSeries bool) view {
	out := view{Phase: working}
	if isSeries && unit.Aired > 0 {
		out.Done, out.Total = int64(min(unit.Files, unit.Aired)), int64(unit.Aired)
		if unit.Files > 0 {
			out.Detail = fmt.Sprintf("%d of %d episodes downloaded.", out.Done, out.Total)
		}
	}
	switch unit.State {
	case arr.Pending:
		return view{Phase: working, Label: "Getting ready"}
	case arr.Unlisted:
		return view{Phase: waiting, Label: "Not released yet", Detail: "Not all episodes are listed yet."}
	case arr.Unreleased:
		out = view{Phase: waiting, Label: "Not released yet"}
		if !unit.Next.IsZero() {
			out.Detail = "Expected on " + unit.Next.Format("2 January 2006") + "."
			if isSeries {
				out.Detail = "The next episode airs on " + unit.Next.Format("2 January 2006") + "."
			}
		}
	case arr.Wanted:
		out.Label = "Searching"
		if !searches {
			out.Label = "Waiting for a release"
		}
		if unit.OtherVersion {
			out.Detail = "Found a Standard version. Still waiting for 4K."
		}
	case arr.Parked:
		out.Label, out.Detail = "Waiting to start", "An administrator needs to start this request."
	case arr.Unmonitored:
		return view{Phase: attention, Label: "On hold", Reason: "Automatic downloads were turned off for this title. An administrator can try again."}
	case arr.Retrying:
		out.Label, out.Detail = "Searching", "A download failed. Searching for another."
	case arr.Failed:
		return view{Phase: attention, Label: "Download failed", Reason: "The download failed. An administrator can try again."}
	case arr.OnDisk:
		return view{Phase: working, Label: "Downloaded", Detail: "Waiting for Silo to add it to the library."}
	case arr.Downloading:
		describeDownload(&out, unit.Progress)
	}
	return out
}

func describeDownload(out *view, progress *arr.Progress) {
	out.Label = "Downloading"
	if progress == nil {
		return
	}
	switch progress.Phase {
	case arr.PhaseQueued:
		out.Label = "Download queued"
	case arr.PhasePaused:
		out.Label = "Download paused"
	case arr.PhaseStalled:
		out.Label = "Download stalled"
	case arr.PhaseImporting:
		out.Label = "Finishing download"
	case arr.PhaseImportBlocked:
		*out = view{Phase: attention, Label: "Could not finish", Reason: "It finished downloading, but could not be added to the library. An administrator needs to check it."}
		return
	}
	if progress.BytesTotal > 0 {
		out.Done, out.Total = progress.BytesTotal-progress.BytesLeft, progress.BytesTotal
	}
}

// quoted is a title in a sentence.
func quoted(title *pluginv1.RequestTitle) string {
	name := "“" + clip(title.GetName(), 100) + "”"
	if title.GetYear() > 0 {
		name += fmt.Sprintf(" (%d)", title.GetYear())
	}
	return name
}

// clip shortens text and drops what cannot be shown.
func clip(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, ""))
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit-1]) + "…"
}

func clipText(text string) string { return clip(text, requestsystem.MaxTextRunes) }

func joinWords(words []string) string {
	switch len(words) {
	case 0:
		return ""
	case 1:
		return words[0]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// wasOrWere is the verb after names of versions and seasons.
func wasOrWere(names []string) string {
	if len(names) == 1 && !strings.HasPrefix(names[0], "Specials") {
		return "was"
	}
	return "were"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// seasonWords names seasons in a sentence: "season 2", "seasons 1 and 3".
func seasonWords(seasons []int) string {
	seasons = slices.Clone(seasons)
	slices.Sort(seasons)
	var words []string
	specials := false
	for _, n := range seasons {
		if n == 0 {
			specials = true
			continue
		}
		words = append(words, fmt.Sprint(n))
	}
	out := ""
	if len(words) > 0 {
		out = plural(len(words), "season ", "seasons ") + joinWords(words)
	}
	if specials {
		if out != "" {
			return out + " and specials"
		}
		return "specials"
	}
	return out
}
