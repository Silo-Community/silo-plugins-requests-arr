# Silo Requests: Sonarr / Radarr

Radarr handles movie requests by TMDB ID. Sonarr handles series requests
by TVDB ID. Add a connection for each service in Silo, then choose its
quality profile and root folder. Silo supplies the connection and its
credentials on each call. The plugin stores no local state.

## Request versions

The plugin supports `request_router.v1` and revision 1 of the SDK's request
fulfillment service. When both sides negotiate `results.v1`, each connection
offers one independently selectable result.

| Connection | Result ID | What Silo checks in the library |
| --- | --- | --- |
| Standard | `standard` | A file with a known height below 2160 |
| 4K instance | `uhd` | A file with a height of 2160 |

Use separate instances to get both copies of a title. Two connections to
the same service URL cannot produce separate orders in one plan. Choose
profiles that deliver the configured resolution. A profile name or an
accepted add alone cannot confirm delivery.

Silo controls routing, version access and approval. An administrator can
let requesters or approvers choose a profile or folder. The choices come
from the selected service. Silo displays numbered folders to requesters.
The plugin checks selections again before ordering. Advanced routes can
supply a folder or override the connection settings. In Standard routing
the plugin selects Sonarr's anime numbering for anime and applies any
configured anime profile, folder and tags.

Older hosts can continue to call `Fulfill` and `CheckStatus`. Imported
`is_default_4k` connections keep their 4K tier. The original
`search_for_movie` and `search_for_missing_episodes` options take priority
over `search_on_add` when reading an old connection. An explicit route
override takes priority over the connection.

## Submission and recovery

Planning makes no changes to either service. A failed lookup before
submission can be retried. If a reply is lost, the plugin checks the
original service, title and requested settings. An ambiguous match stays
unconfirmed. Status checks never resubmit an add or start a search.
If Sonarr accepted a series but its monitoring setup failed, Silo keeps
the series ID so an administrator can check the existing entry before retrying.

## Existing Radarr movies

For an approved movie request, the plugin first looks up the TMDB ID in the
selected Radarr instance. If the movie already exists, the plugin reuses its
Radarr ID. It keeps the existing profile, folder and tags. A conflict with
an explicitly chosen profile or folder stops the request before any edit.

**Monitor movies** defaults to on. Turn it off to keep existing monitoring
unchanged and add new movies unmonitored. With **Search on add** enabled,
it asks Radarr to search if the movie has no file, no queue entry and no
active movie search. If the plugin cannot check or confirm a search, it
still returns the existing movie ID with a warning. Checking status or
recovering a lost add response never changes monitoring or starts a search.

## Season requests

The plugin declares `supports_seasons`, so Silo can send it a series request
that names seasons, including a request for the seasons a series in the
library is missing.

Silo uses TMDB season numbers. Sonarr sometimes splits one TMDB season
across several seasons or groups several into one.

When Silo supplies a first air date and episode count, the plugin looks for
the premiere on that date, then the following day, then the previous day
if that episode starts a Sonarr season. Without a match or both pieces of
information, it uses the season number. Specials always use season 0.

Starting at the premiere, the plugin counts the requested number of
regular episodes in air date order. It sets season flags when the
request covers a full Sonarr season. For part of a season, it monitors
only the matched episodes and searches for those still missing. For
example, if a 60-episode request spans three Sonarr seasons of 24 episodes,
the plugin selects the first two seasons and the first 12 episodes of
the third. People still request seasons in Silo.

- For a new series, the plugin leaves future seasons unmonitored. When
  matching by date, it waits up to 20 seconds for Sonarr to finish adding
  the series before it sets monitoring and runs any searches.
- If Sonarr is still adding the series and no target succeeded, Silo can
  retry the submission. When another quality already succeeded, an admin
  may need to retry the failed quality.
- On an existing series the plugin restores monitoring for the requested
  seasons and episodes without turning off other monitoring. A whole-series
  request follows the connection's Monitor policy. Recent includes the
  previous 90 days and future episodes. Specials require an explicit request.
  A conflicting profile or folder choice stops the request before any edit.
- With Search on add enabled, the plugin searches only for missing, aired
  episodes outside the download queue and active searches. If it cannot
  confirm that search, Silo records a warning alongside the reused series ID.
  Status checks never issue searches. If a date-matched add loses its reply,
  the initial submission can still finish monitoring and search because the
  add itself left every season off and did not ask for a search.
- Turning on a season in Sonarr also enables all of its episodes. For Recent
  and Future, the plugin restores previously unmonitored episodes outside the
  policy. If that update fails, check episode monitoring before retrying.
- Only the selected seasons and episodes count toward progress and completion.
  If Sonarr later lists a missing, aired episode that it isn't monitoring,
  the plugin flags the target for an admin to retry.

The connection's Monitor policy applies only to whole series requests.
**Search for quality upgrades on add** lets Sonarr look for episodes below
the selected quality cutoff. It defaults to off.

## Download progress

The plugin declares `reports_download_progress` and reports how far a
request's downloads are while they sit in the Sonarr or Radarr queue: a phase
(waiting, downloading, paused, stalled, importing, or import blocked), the
size and bytes left, and the latest estimated completion time. It reads the
same queue the plugin already checks for the request's status, so it needs no
settings.

- A season pack counts once, although Sonarr lists it under every episode.
- A season request counts only downloads for the selected seasons and episodes.
- While any of a request's downloads has no known size yet, the size and bytes
  left are reported as 0, so Silo shows no percentage rather than an
  overstated one.
- While any of a request's downloads has failed, no progress is reported for
  it.

## Failed downloads

When Sonarr or Radarr reports one of a request's downloads as failed, the
plugin reads the service's Redownload Failed setting (Settings > Download
Clients > Failed Download Handling) to decide what Silo should do.

- With it on, the default, the service blocklists the release and searches
  for another, so the request stays in progress, with a message that the
  download failed and the service is looking for another release.
- With it off, nothing fetches the title again, so the plugin reports that
  server's part of the request as failed, with the reason. Silo marks the
  request failed, and an admin can retry it.
- When the setting cannot be read, the plugin treats it as on, so a
  transient error never fails a request.

The setting is read only while a request has a failed download, so other
status checks cost no extra call. A season request only considers failures
for the selected seasons and episodes.

## Metadata language (Sonarr v5)

Sonarr v5 keeps a metadata language for each series and fetches its titles
and descriptions in that language. A Sonarr connection's Metadata language
picks the language for the series the plugin adds, and a route can override
it.

- Without a choice, a new series gets Sonarr's own preferred metadata
  language (Settings > Metadata Source). Sonarr v5 would otherwise add it in
  English.
- The admin form lists Sonarr's preferred language first and fills an empty
  choice with it.
- If Sonarr's preferred language cannot be read, the add fails and Silo
  retries it, rather than adding the series in English.
- A series Sonarr already has keeps its language.
- Sonarr v4 has no per-series language: the setting offers no choices there
  and the plugin sends none.

## Build

```sh
make build
```

This produces a `plugin` binary. Use `make build-all` to cross-compile the
release matrix (linux/amd64, linux/arm64, darwin/arm64, freebsd/amd64,
freebsd/arm64) into `dist/`.

## Community maintenance

This is an approved community plugin maintained in the
[`Silo-Community`](https://github.com/Silo-Community) organization. Use
[GitHub Issues](https://github.com/Silo-Community/silo-plugins-requests-arr/issues)
for support and bug reports. Security reports should follow
[`SECURITY.md`](SECURITY.md).

The plugin consumes the published
[`silo-plugin-sdk`](https://github.com/Silo-Server/silo-plugin-sdk); CI rejects
machine-local SDK replacement directives.

## Releases

Releases are signed with GitHub artifact attestations. [CONTRIBUTING.md](CONTRIBUTING.md#release)
describes how maintainers cut a release and how to verify a downloaded binary.

## License

Licensed under AGPL-3.0. See [`LICENSE`](LICENSE).
