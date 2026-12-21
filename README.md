# Radarr and Sonarr request plugins for Silo

This repository holds two plugins. Use one of them.

| Plugin | What runs requests | Needs |
| --- | --- | --- |
| [Silo Requests](#silo-requests) (`silo.requests`) | The plugin | A Silo server with `request_system.v1`. No released version has it yet |
| [Sonarr & Radarr Requests](#sonarr--radarr-requests) (`silo.requests.arr`) | Silo. The plugin orders what Silo has approved | Any current Silo server |

## Silo Requests

People ask for a movie, a series or single seasons in any Silo app. The plugin
orders it from Radarr or Sonarr and follows it until it is in the library. Silo
decides who may ask, how often, who gets 4K and whose requests need approval.

- **Versions.** Standard, and 4K when a 4K server is set up. One request can ask
  for both, and each is followed on its own. Someone who does not choose gets
  Standard.
- **Seasons.** The form lists the seasons Silo knows and marks those that are in
  the library or requested already. Choosing none asks for the whole series
  without the specials. If Silo does not know the seasons, the form asks for
  their numbers. A season that Sonarr numbers differently is found by its first
  air date and number of episodes, or by its number when no date matches.
- **Status.** A request says what it is doing: waiting for approval, searching,
  downloading with progress, not released yet, available. A request for seasons
  shows each season.
- **Actions.** Approve, decline with a reason, cancel, and try again after
  something went wrong. Cancelling never removes a title from Radarr or Sonarr.
- **What is there already.** A title in Radarr or Sonarr is reused. If its file
  is missing, the plugin turns monitoring on and searches. It never changes a
  title's quality profile.

### Set it up

1. Install the plugin and choose it as Silo's request system.
2. Open **Requests: servers** in the admin menu.
3. Enter the address and API key of Radarr, Sonarr or both, and select
   **Connect**. Then choose a quality profile and a root folder.
4. To offer 4K, add a separate 4K Radarr or 4K Sonarr. One server holds a title
   once, so it cannot serve both versions.

A Standard profile must not allow 2160p, because people without 4K access could
get 4K through it. A 4K profile has to allow it. The plugin checks this when you
save and again before it orders. If a profile stops fitting, the request asks for
an administrator and goes on by itself once the profile is right.

Each server has the options of the older plugin: tags, search right away, minimum
availability, series type, season folders, metadata language, what to monitor of
a whole series, and other settings for anime. **Monitor movies** off adds a movie
and searches for nothing.

### When something is deleted

| What happened | The request | What the plugin does |
| --- | --- | --- |
| The file was deleted | Removed. It can be requested again | A new request monitors the title and searches |
| The title was deleted from Radarr or Sonarr before it arrived | Removed from Radarr (or Sonarr) | Stops. Whoever may approve requests can try again |
| The file and the title were deleted | Removed. It can be requested again | A new request adds the title |
| The title was deleted and the file kept | Still available | Nothing |
| Only the 4K copy or one season was deleted | Only that part changes | The same, for that part |
| Radarr or Sonarr does not answer | No change | Waits and tries again |

The plugin never requests anything again by itself. If an address in the settings
now leads to another server that does not have the title, the request asks for an
administrator and nothing is sent.

### What it does not do yet

- It does not take over requests made with Silo's built-in system or with another
  plugin.
- It has one Standard and one 4K server for each of Radarr and Sonarr, and no
  routing rules by genre, language or person.
- After you change the settings on a deployment with several Silo servers, the
  other servers use the old ones until the plugin restarts there.

## Sonarr & Radarr Requests

A Silo host plugin that fulfills Silo content requests (movies and series)
against one or more Sonarr/Radarr instances. It implements the
`request_router.v1` capability defined in the Silo plugin SDK, letting Silo
route an approved request to the correct instance (HD vs. 4K, anime overrides,
per-instance root folder / quality profile / tags) and trigger the add + search.

The plugin is stateless: it stores nothing. All credentials and per-connection
configuration (service endpoint, API key, root folder, quality profile, tags,
default/4K/anime flags, etc.) are supplied by the Silo host on every call.

### Season requests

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
regular episodes in air date order. It uses a season search when the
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
- Existing series keep their other monitoring settings. The plugin skips
  searches for complete seasons and honors the connection's search setting.
- Only the selected seasons and episodes count toward progress and completion.
  If Sonarr later lists a missing, aired episode that it isn't monitoring,
  the plugin flags the target for an admin to retry.

The connection's Monitor policy applies only to whole-series requests. Radarr
ignores seasons.

### Download progress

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

### Failed downloads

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

### Metadata language (Sonarr v5)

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

This produces `plugin` (Sonarr & Radarr Requests) and `silo-requests/plugin`
(Silo Requests). Use `make build-all` to cross-compile the release matrix
(linux/amd64, linux/arm64, darwin/arm64, freebsd/amd64, freebsd/arm64) into
`dist/` and `dist/silo-requests/`.

## Community maintenance

These are community plugins maintained in the
[`Silo-Community`](https://github.com/Silo-Community) organization. Use
[GitHub Issues](https://github.com/Silo-Community/silo-plugins-requests-arr/issues)
for support and bug reports. Security reports should follow
[`SECURITY.md`](SECURITY.md).

The plugins consume the published
[`silo-plugin-sdk`](https://github.com/Silo-Server/silo-plugin-sdk); CI rejects
machine-local SDK replacement directives.

## Releases

Sonarr & Radarr Requests is released from here; Silo Requests has no release yet.
Releases are signed with GitHub artifact attestations. [CONTRIBUTING.md](CONTRIBUTING.md#release)
describes how maintainers cut a release and how to verify a downloaded binary.

## License

Licensed under AGPL-3.0. See [`LICENSE`](LICENSE).
