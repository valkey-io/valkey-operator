# Releasing

How maintainers branch, backport and publish releases.

## Release branches

From 1.0, each minor release has a branch named `release-X.Y`, cut from `main` once the release has a candidate. Its later release candidates, its release and its patch releases are tagged from that branch (`v1.0.0-rc2`, `v1.0.0`, `v1.0.1`). `main` moves on to the next minor.

To cut a branch, push the chosen `main` commit to `refs/heads/release-X.Y`, then add the branch to the ruleset that protects `main`. That ruleset enforces required status checks when a branch is created, so the branch has to exist before it is covered.

## Backports

Every change merges to `main` first. To ship a fix in a release, open a second PR against `release-X.Y` that cherry-picks the merged commit with `git cherry-pick -x <sha>` and links the original PR. Release branches take fixes only; features wait for the next minor release.

## Publishing a release

Draft a GitHub release with the new tag (for example `v1.0.1`) and set its target to `release-X.Y` or a commit on it. Publishing the release creates the tag, and the Publish workflow builds that commit and pushes the images.

## Image tags

| Event | Tags on `ghcr.io/valkey-io/valkey-operator` and `docker.io/valkey/valkey-operator` |
|---|---|
| Push to `main` | `main`, short SHA |
| Push to `release-X.Y` | `release-X.Y`, short SHA |
| Tag `vX.Y.Z` | `vX.Y.Z`, `X.Y.Z`, `X.Y`, `vX.Y`, short SHA, and `latest` when it is the highest stable `vX.Y.Z` tag |
| Tag `vX.Y.Z-rcN` | `vX.Y.Z-rcN`, `X.Y.Z-rcN`, short SHA |

## Docker Hub

The Publish workflow pushes to `ghcr.io` only. Its `mirror-dockerhub` job then copies each published tag to `docker.io/valkey/valkey-operator` by digest. A Docker Hub failure fails only that job, not the `ghcr.io` publish.

A release tag that already exists on Docker Hub is never moved. If its digest differs from `ghcr.io`, the job fails and leaves the tag as it is.

To copy tags again, for example after a failed mirror job, run the workflow by hand with the tags to copy. Only the mirror job runs, and tags already in sync are skipped:

```sh
gh workflow run publish.yml --repo valkey-io/valkey-operator -f tags="v1.0.1 1.0.1 1.0 v1.0 latest"
```

The `dockerhub-description` job updates the Docker Hub page from `dockerhub-description.md` on each push to `main`.
