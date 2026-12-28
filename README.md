# Sonarr & Radarr Requests

Sonarr & Radarr Requests (`silo.requests.arr`) runs movie and series requests
in Silo. Update Silo to a version that supports `request_system.v1` before
installing this version of the plugin.

## How requests work

People can request movies, series, or specific seasons in any Silo app. The
plugin sends requests to Radarr or Sonarr and tracks them until they arrive in
the library. Silo controls who can request titles, request limits, 4K access,
and which requests need approval.

- **Versions.** Standard, plus 4K when a 4K server is configured. One request
  can include both, and each version is tracked separately. If no version is
  chosen, the request defaults to Standard.
- **Seasons.** The form lists the seasons Silo knows and marks any already in
  the library or requested. Leaving all seasons unselected requests the whole
  series without specials. If Silo does not have a season list, the form asks
  for season numbers instead. When Sonarr numbers seasons differently, the
  plugin matches by first air date and episode count, falling back to season
  number. If the matching season in Sonarr is not clear yet, the request waits
  and checks again.
- **Status.** Requests show their current state, including waiting for approval,
  searching, downloading (with progress), not released yet, and available.
  Season requests show each season separately.
- **Actions.** Approve, decline with an optional reason, cancel, or try again
  after an error. Canceling never removes a title from Radarr or Sonarr.
- **Existing titles.** The plugin reuses titles already in Radarr or Sonarr. If
  files are missing, it turns on monitoring and searches. It never changes a
  title's quality profile.

Whole-series requests wait when Silo reports episode metadata gaps, and the
plugin counts only playable episodes visible to the requester. When
importing existing settings, blank optional selections stay unset and leave
server defaults unchanged.

### Set it up

1. Install or update the plugin.
2. Open **Settings > Requests** and choose Sonarr & Radarr Requests under **Run
   requests with**.
3. To reuse settings from an older version of Silo, select **Import existing
   settings** when confirming the switch. Silo copies enabled servers and their
   API keys when the plugin has no settings yet.
4. To configure a server yourself, open **Radarr** or **Sonarr** under **Plugin
   settings**. Enter the address and API key, then select **Check connection**.
   Choose a quality profile and root folder, then save.
5. To offer 4K, add a separate 4K Radarr or 4K Sonarr server. Each server can
   hold a title only once, so one cannot serve both versions.

The import follows your saved routing mode. Standard copies the main servers
and skips paused rules. In Advanced, **Everything else** selects the main
servers, and compatible rules keep their order, conditions, and overrides. If
a rule uses an unsupported override, such as a different monitoring policy,
the import stops without copying any settings.

If you change a server's address, you must enter its API key again.

A Standard quality profile must not allow 2160p, so people without 4K access
cannot receive 4K versions. A 4K profile must allow 2160p. The plugin checks
this when you save and again before ordering. If a profile no longer matches,
the request notifies approvers and resumes automatically once the profile is
fixed.

Server options include tags, search right away, minimum availability, series
type, season folders, metadata language, whole-series monitoring policy, and
anime overrides. Turning **Monitor movies** off adds movies unmonitored
without searching.

For anime overrides, the plugin uses Silo's anime classification when known and falls back to the genres from Radarr or Sonarr otherwise. When a delivered regular season from a whole-series request is lost while other delivered seasons remain, the request reports which season was deleted and does not reorder it. If all delivered seasons disappear and a single partial or hidden copy returns, the request stays removed until each delivered season returns with complete, visible media.

### Rules and more servers

Rules send specific titles elsewhere, such as anime to a separate Sonarr or
family movies to another folder. Manage rules in Silo under **Settings >
Requests**, where you can set their order, choose what they match (genre,
language, rating, requester, and more), and test them against a title.
Separately for Standard and 4K, each rule can set:

- **A server.** Either a main server or one added under **More Radarr servers**
  or **More Sonarr servers**. Extra servers receive only what a rule sends them.
- **Settings on that server.** Quality profile, root folder, tags, and minimum
  availability (movies) or series type (series). Any setting you leave unset
  stays as configured on the server, including its anime overrides.
- **No 4K copy.** 4K is not offered for matching titles.

For each version, the first matching rule that chooses a server or "No 4K copy"
decides. If no rule decides, the title goes to the main server. If there is no
main Standard server, people can request only titles that a rule sends to a
Standard server.

- The plugin saves the choice with the request. Approving a request or trying it
  again re-evaluates the current rules, but only for a version that has not been
  sent yet, whose title was removed from its server, or whose server is no longer
  configured. Any other version stays on its server, even after a failed
  download, so two servers never look for the same title. To move it, delete the
  title from the old server before trying again.
- Silo keeps your rules if you uninstall the plugin, but not its servers. After
  adding extra servers again, choose them again in the rules that used them.
- If a rule names a server that was removed or belongs to the other version, or
  a quality profile that does not fit, the plugin sends nothing and notifies
  approvers. It never falls back to another server.
- Rules do not check your other servers for existing titles. If a series is
  already in one Sonarr and a rule now chooses another, new seasons go to the
  second server.
- Requesters never see server or rule names.

### When something is deleted

| What happened | Request status | What the plugin does |
| --- | --- | --- |
| The file was deleted | Removed. Can be requested again | A new request monitors the title and searches |
| The title was deleted from Radarr or Sonarr before it arrived | Removed before arrival | Stops. Approvers can try again |
| Both the file and the title were deleted | Removed. Can be requested again | A new request adds the title again |
| The title was deleted, but the file was kept | Still available | Nothing |
| The Standard file is gone, but a 4K file is in the library | Only in 4K. Standard can be requested again | Nothing until someone requests it |
| Only the 4K version or one season was deleted | Only that part changes | Same as above, for that part |
| Radarr or Sonarr is not responding | No change | Waits and checks again |

The plugin never re-requests deleted titles on its own. If a server address in
settings is changed to a different server that does not have the title, the
request notifies approvers and sends nothing.

If monitoring for a requested season is turned off in Sonarr, the plugin turns
it back on once, in case another change undid it. If it is turned off again, the
plugin leaves it off, and an administrator can try again.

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
