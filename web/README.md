# Menagerie web UI

The workspace service serves this React and TypeScript app and owns every route under `/api` and `/auth`. The browser remembers the workspace list view. The service keeps the workspaces, their jobs and the interview documents.

## Screens

| Path                               | Screen                                                                                                                                        |
| ---------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------- |
| `/`                                | Every workspace, its container state and its job. With several hosts, switch between host groups and an alphabetical list with a host filter. |
| `/hosts`                           | See each host, approve pending keys, set up new hosts, and review takeovers.                                                                  |
| `/create`                          | Choose the host when there is more than one, choose a template and a backup repository, name the workspace, and answer the interview.         |
| `/workspaces/{name}/upgrade`       | Choose the template version, then answer its interview.                                                                                       |
| `/workspaces/{name}/move`          | Choose another host, read the plan, choose volumes, then follow the move.                                                                     |
| A workspace route with `?job={id}` | Follow that job's events.                                                                                                                     |

## Contracts

- Workspaces, templates, jobs and interview jobs: `docs/specifications/workspace-api.yml`
  in the repository root (owned by the workspace service).
- How the browser answers interviews: [`docs/interview-form.yml`](docs/interview-form.yml).
- Sign-in: any `401` sends the browser to `/auth/login?return=<path>`, with
  one redirect for one lost session; **Sign out** posts to `/auth/logout`.

## Commands

Node 26 and pnpm 12 (pinned by `packageManager`) are required.

```sh
pnpm install --frozen-lockfile
pnpm build          # type-checks, then writes dist/
pnpm test           # unit and component tests (Vitest, jsdom)
pnpm test:browser   # browser tests (Playwright, Chromium) against dist/
pnpm lint           # ESLint and Prettier
pnpm check          # all of the above, in order
```

`pnpm test:browser` needs a build first and the Chromium revision that
`@playwright/test` names (`pnpm exec playwright install chromium`).
Screenshots of every screen are written to `evidence/screenshots/`
(ignored by Git).

For local work, run `node test/fixture-server/main.ts` (port 4318) and
`pnpm dev`; Vite proxies `/api` and `/auth` to `MENAGERIE_URL`, which defaults
to that fixture server. Point `MENAGERIE_URL` at a running workspace service to
use the real one.

## Integrated run

`test/integrated/run.sh` drives the built UI against the real workspace
service. It uses the test-only fixture `TestBrowserFixture`
(`backend/cmd/menagerie`, tags `pocketid browser`), which provides:

- the service composed as `main` composes it, from a configuration file;
- the Rust template service, with a generic two-version template;
- an isolated SSH Git host and agent holding the workspace repository;
- a disposable Pocket ID, with a manager and a non-manager;
- workspace devcontainers on an owned `docker:dind` daemon.

No credential is read; the fixture generates every key.

```sh
web/test/integrated/run.sh up <scratch>    # builds web/ first, then starts everything
web/test/integrated/run.sh test <scratch>  # Playwright: playwright.integrated.config.ts
web/test/integrated/run.sh down <scratch>  # stops this run's fixture, removes its daemon
```

`<scratch>` must be a folder that the ambient Docker daemon sees at the same
path, so a folder under `/workspaces` or `$HOME` works and a container-private
`/tmp` does not. `up` checks this before it starts. Each subcommand acts on
the run whose state `up` saved in `<scratch>`. `down` shuts down the saved
control endpoint only after `/identity` answers with that run's root, so
`down` stops only its own run, whatever ports the environment names. From the
repository root, `task test:integrated` runs `up` and `test` in a new folder
under `~/.cache/menagerie` and always ends with `down`. While the fixture is
up, the service is at `http://localhost:18630`. The control endpoint at
`http://127.0.0.1:18631/signin-link?user=sample-manager` gives a one-time
Pocket ID sign-in link.

## Embedding

`embed.go` (package `web`) embeds `dist/` and exports `web.FS`, rooted at the
build output. `dist/.gitkeep` keeps the embed pattern valid before a build;
the Vite build writes it back after emptying `dist/`. Build the UI before the
Go binary to serve it.

## Test fixtures

`test/fixture-server/` is a test-only stand-in for the workspace service's
browser routes. It has no OIDC, Docker or Toha, and Menagerie never runs it.

`test/fixtures/toha/documents/` holds interview documents produced by a real
Toha build from the generic `sample-kit` template; `PRODUCER` names the build.
`generate.sh` reproduces them. Two documents are not plain producer output:

- `upgrade-batch-1.json` is the Toha CLI's staged update batch, which asks
  every question with the recorded answers as defaults.
- `upgrade-batch-uncovered.json` is that document narrowed by the generator
  to the one question the first version did not ask. It shows how the UI
  renders a one-question batch; it is not evidence of Toha's replay.

## Dependency notes

The `typescript-eslint` 8.76.0 peer range for TypeScript is `>=4.8.4 <6.1.0`.

Keep TypeScript at 6.0.3 until `typescript-eslint` supports TypeScript 7.
