# Contributing to the Radarr and Sonarr request plugins

The [Silo contribution guide](https://github.com/Silo-Server/.github/blob/main/CONTRIBUTING.md)
covers project-wide coordination, focused changes, evidence, AI disclosure, and
pull request expectations. Those requirements apply here; this guide adds the
plugin-specific workflow.

## Before you start

We accept pull requests from maintainers and eligible contributors. Contributors
need a previous pull request merged in a Silo repository or a maintainer’s
invitation.

Bug fixes do not require a new issue. Describe the problem and how you verified
the fix in the pull request. Link an existing issue if one covers the bug.

## Two plugins, one repository

The root holds Sonarr & Radarr Requests (`silo.requests.arr`), and
[`silo-requests`](silo-requests) holds Silo Requests (`silo.requests`). Both use
`internal/arr` to talk to Radarr and Sonarr.

- Keep `request_system.v1` out of the root `manifest.json`. A Silo server that
  does not know a capability refuses the whole plugin, which would cut off
  everyone who has the older one.
- A change in `internal/arr` can reach both plugins. The older plugin's tests
  have to pass unchanged unless the change is meant for it.
- `internal/arr/arrtest` has fake Radarr and Sonarr servers. When you use
  another call of theirs, check the call in their source before you add it to
  the fakes.

## Release

This section is about Sonarr & Radarr Requests. Silo Requests has
[no releases yet](#releasing-silo-requests).

Maintainers cut releases. Pushing a `v<semver>` tag runs
[`release.yml`](.github/workflows/release.yml), which calls the shared
`Silo-Server/.github` plugin release workflow. It builds the binaries, signs
them with GitHub artifact attestations, publishes the GitHub release, and asks
the [approved community catalog](https://github.com/Silo-Community/silo-plugins) to
pick it up. There is no manual-dispatch release.

The catalog is notified only for a full release, and only when this repository
has the `SILO_PLUGINS_DISPATCH_TOKEN` secret. A prerelease tag (`vX.Y.Z-rc.1`)
publishes a GitHub prerelease and never notifies the catalog. If a full
release's notification failed, or was skipped because the secret was missing,
set the secret and re-run the release run's `Notify the silo-plugins catalog`
job.

1. Open a pull request that sets `version` in `manifest.json` to the new
   version (for example `0.1.12`), and merge it.
2. Tag the commit that pull request put on `main` and push the tag. Tag that
   commit itself, not a later one:

   ```sh
   git switch main && git pull --ff-only
   git tag v0.1.12 <commit that changed manifest.json>
   git push origin v0.1.12
   ```

The workflow fails without publishing anything if the tag is not `v<semver>`,
`manifest.json` `version` does not match the tag, or the tagged commit is not
the commit on `main` that changed `version`. Only that one commit can be
released for a version. Do not move or delete a pushed tag; fix `manifest.json`
in a new pull request and tag the next version.

Each release carries `plugin-<os>-<arch>` binaries, `checksums.txt`, and
`plugin.sigstore.json`. To verify a download, check its attestation with the
GitHub CLI, naming the release's tag:

```sh
gh attestation verify plugin-linux-amd64 \
  --repo Silo-Community/silo-plugins-requests-arr \
  --cert-identity https://github.com/Silo-Server/.github/.github/workflows/plugin-release.yml@refs/heads/main \
  --source-ref refs/tags/vX.Y.Z \
  --deny-self-hosted-runners
```

It confirms that the shared release workflow on its `main` branch built the
binary from that tag of this repository. To check
against the bundle shipped with the release instead of fetching the attestation
from GitHub, add `--bundle plugin.sigstore.json`; `gh` still fetches Sigstore's
trusted root unless you follow GitHub's
[offline verification steps](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/verify-attestations-offline).
Verify before running a downloaded binary.
`sha256sum plugin-linux-amd64` (on macOS, `shasum -a 256 plugin-darwin-arm64`)
must also match the binary's line in `checksums.txt`.

### Releasing Silo Requests

Nothing publishes Silo Requests yet. The shared workflow reads `manifest.json`
in the root, builds the root package and takes `v<semver>` tags, and all three
belong to the older plugin. Before a first release:

1. Give the shared `plugin-release.yml` an input for the plugin's directory. It
   has to read the version from that directory's `manifest.json`, look for the
   commit that raised it there, and build that package.
2. Let it take tags with the directory in front, such as
   `silo-requests/v0.1.0`, so that the two plugins' versions do not collide.
   Such a release must not become the repository's latest one, which belongs to
   the older plugin.
3. Add a workflow here that runs for `silo-requests/v*` and passes the
   directory. `release.yml` keeps its `v*` filter, which does not match a tag
   with a slash.
4. Add Silo Requests to the community catalog as a plugin of its own.
