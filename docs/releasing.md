# Releasing Ether

## Two lines

Stable and beta are lines of their own, so that stable takes only proven fixes while
new work goes on in the betas.

| Line | Branch | Versions |
| --- | --- | --- |
| Stable | `stable/0.4.2`, one branch per stable version | `v0.4.2`, and a hotfix only for a loss, a crash or a failed update |
| Beta | `beta` | `v0.4.5-beta.1` and on, above every stable version that is planned |

- **Every fix goes into `beta` first.** Take it over to the stable branch with
  `git cherry-pick -x` once it is proven. Stable gets no new features and no
  migrations: a server that goes back from a beta must be able to read its database.
- **The beta takes a number above every stable release that is planned.** A server on
  the beta channel takes the higher version of both channels: a stable `v0.4.4` would
  replace `v0.4.4-beta.1` and take its server back to the older line. So before a
  stable release with the beta's number is published from the stable line, the beta
  goes out with a higher one and the same fix.
- **Docker:** `latest` follows stable releases. `beta` moves only to a version higher
  than what both channels offer, so a hotfix leaves it alone.
- A tag needs green push CI on its exact commit. Pushes to `main`, `beta` and
  `stable/**` run it.
- Each line has its own notes in `release-notes/<tag>.md`. The notes of a stable
  release say what changed since the last stable release, not since the last beta.

## Rolling betas

Merge finished changes into `beta`. In `release-notes/unreleased.md`, append one
plain-words bullet per merged change, ending with `(#123, thanks @contributor)`.
Include the bullet in the same push as the change when possible. The train
moves the bullets covered by the release into `release-notes/<tag>.md` and
keeps their section headings. Later bullets stay in Unreleased under their
section headings. When a hand-written draft already exists for the tag, the
train appends the covered bullets under a final “Also in this beta” section.
If there are no bullets for the release, it uses recent merge subjects.

This command runs on a schedule, about every eight hours, using the Play gate's JSON file:

```sh
go run ./scripts/beta-train --play-gate /path/to/play-result.json
```

Add `--dry-run` to see the decisions and proposed notes. The JSON holds `sha`,
`version`, `passed`, `finishedAt` (RFC 3339) and `details`. The coordinator's
Git and GitHub credentials must be able to push to `beta`, create beta tags,
and approve the `release-publish` environment. Schedule a single train run at
a time. If it exits after pushing a tag, the next run resumes that release.
A failed release workflow needs attention before the next beta can publish.

The train takes the newest commit on `origin/beta` with successful push CI
that is covered by the last Play pass. The certification matrix must also pass
at that commit. New beta pushes cancel superseded runs. When Play or green
push CI is still pending for all new commits, the train tries again on its
next scheduled run. The release workflow also requires green push CI for the
tagged SHA.

`release-notes/beta-version` sets the target version, `v0.4.5` now.
Each series starts at `-beta.1`. Once that version has a stable release, the train
moves to the next patch number. The annotated tag points to the verified commit and
carries the same notes as the separate notes commit on `beta`. The train
approves the beta's `release-publish` deployment using the coordinator's
GitHub credentials.

Servers with Beta and automatic updates enabled can update after the server
has been idle, at any hour. Stable keeps its scheduled window, which defaults
to 03:00–06:00. Production stays on Stable.

## Final release

With owner approval, cut `stable/X.Y.Z` from the accepted beta commit and take
proven fixes over from `beta`. Write `release-notes/vX.Y.Z.md`, set `version` and
`appVersion` in `packaging/helm/ether/Chart.yaml`, run the certification gate for
the version, and wait for successful push CI on the exact release commit. Tag that
commit `vX.Y.Z`. Review the built release and approve `release-publish` in GitHub
Actions with the owner's approval. Afterwards bring `main`, which shows the public
README and docs, to the released commit. Update `release-notes/beta-version` on
`beta` for the next version when the line is cut.
