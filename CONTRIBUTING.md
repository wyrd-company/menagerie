# Contributing to Menagerie

Thank you for helping. This page covers how to propose a change and what
gets accepted. Everything that runs is a `task` verb; `task --list` shows them.

## Before you start

- Open an issue first for a new capability or a change in behavior, so we can
  agree on the shape before you write it. Small fixes can go straight to a
  pull request.
- Menagerie works from its technical design,
  [`docs/technical-designs/menagerie.yml`](docs/technical-designs/menagerie.yml),
  and the specifications in [`docs/specifications/`](docs/specifications/). A
  change that departs from them changes the document in the same pull request.
- Say "workspace" for the folder and its devcontainer, in code, API and UI.

## Development environment

The repository's devcontainer has every tool the checks use. Without it you
need Go, Rust, Node.js with pnpm, Task, Docker and the linters that
`.devcontainer/devcontainer.json` installs.

## Making a change

- Write tests with the change. The live suites run real services: a
  disposable Docker daemon, OpenBao, Pocket ID and the built image. They do
  not replace a real dependency with a mock.
- Test fixtures use generic names and generated keys only.
- Run `task check` before you push. It runs everything CI runs, so it needs
  Docker that may start privileged containers.
- A user-visible change carries a change intent written with `intentional add`.
  Do not edit `CHANGELOG.md`; releases write it.
- Commit messages and pull request titles are conventional commits. Pull
  requests are squash-merged, so the title becomes the commit on `main`.

## Releases

Public documentation lives in `docs/user/`. Each page has `product: menagerie`
front matter and appears in the navigation in `docs/user/docs.yml`; put its
assets in `docs/user/assets/`, downloadable examples in `docs/user/examples/`,
and regenerate `docs/user/reference/` with `task docs:reference` (`task docs:check`
verifies freshness, links, examples, and asset usage). Add a `menagerie-docs`
change intent for public documentation changes. Intentional writes the product
and docs versions in `docs/user/docs.yml`.

Intentional versions Menagerie and writes `CHANGELOG.md`. After CI passes on `main`, the Version workflow applies pending intents and tags the release. You can run `task release:rehearse` to verify the next release in a scratch clone.

For a code release, the Release workflow builds and smoke tests a candidate image, then promotes its digest to the release tags on GHCR. The code hook publishes the GitHub Release with the changelog notes before it publishes `docs/user/` to wyrd.foo. A docs-only release publishes to wyrd.foo first, then publishes its GitHub Release at `menagerie-docs@<version>` with the docs changelog notes.

To recover a failed release, re-run the failed jobs. To publish docs again from an existing tag or commit, dispatch Publish docs with its `ref`. For a code tag, its GitHub Release must already be public.
