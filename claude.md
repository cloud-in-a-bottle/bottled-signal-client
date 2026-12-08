- read README.md and style_guide.md at the beginning of every session.
- on first init, run `just setup` — this installs dependencies, the pre-commit hooks, and the playwright chromium browser. pre-commit runs gofmt, go vet and ruff on commit.
- the app is Go. Go builds and tests need `-tags sqlite_fts5`; `just` recipes set it via `GOFLAGS`, so prefer `just test-go` etc, or export `GOFLAGS=-tags=sqlite_fts5` yourself.
- python (via uv) is only for the container tests in `tests/`: `uv run pytest`.
- this is an OpenHost app. `openhost.toml` is the app manifest.
- the app serves on port 8080 and exposes a `/health` endpoint. see "deploying & debugging on openhost" below.
- tests use the OpenHost test harness (the `openhost[test-harness]` package, imported as `openhost_test_harness`): each run builds the Dockerfile, runs the app under podman per `openhost.toml`, and fronts it with the real OpenHost router. so `uv run pytest` requires podman running on the host. `stack.url` goes through the router and requires owner auth (use `stack.owner_session` for requests, or `stack.playwright_login(page)` for browser tests); `stack.app_url` hits the container directly.
- most of the UI, store and bridge plumbing is in bottled-bridge-core (github.com/cloud-in-a-bottle/bottled-bridge-core), shared with bottled-fb-messenger, bottled-whatsapp and bottled-instagram. it's an ordinary module dependency: change the core repo, push, then `just update-core <ref>` here. what's Signal-specific (the signal-cli connector, backups, the account settings) is here.
- the Go tests' fake signal-cli (`internal/signaltest`) mirrors signal-cli 0.14.11's JSON shapes (its `src/main/java/org/asamk/signal/json` records and command arguments); check the real thing there when changing what the connector sends or reads.
- signal-cli is built from cloud-in-a-bottle's fork (github.com/cloud-in-a-bottle/signal-cli, branch `bottled`; its `FORK.md` lists the changes). keep its changes small, so they rebase onto each upstream release; a tag like `v0.14.11-bottled.1` makes its CI publish a release, which the Dockerfile pins by version and checksum.

## deploying & debugging on openhost

- openhost is a cloud platform for self-hosting apps. there's context on openhost at `~/openhost`; read `docs/src/creating_an_app.md` there for how apps are built and run.
- instances are managed via the `oh` cli. `oh instance list` shows the configured instances and the URL each is available at. the user will tell you which instance to use; do not touch the others. most commands take `--instance <name>`.
- these instances have web servers facing the public internet. be careful with anything that could open unsecured public access — eg adding `public_paths` in `openhost.toml`.
- prefer `oh` commands for debugging since they handle auth: `oh instance ssh` and `oh curl`. `oh instance token --instance <name>` gives a raw API token (Bearer auth) only if absolutely necessary — better not to see it, and never put it anywhere that might get committed.
- typical deploy loop: commit + push, then `oh app reload <app> --update --wait --instance <name>` to pull the changes and reload, then `oh app logs <app> --instance <name>` to check the logs.
- to test pages in a browser as the user would see them, use playwright and inject the API token as a Bearer header — this matches a request made with the owner's login cookies.

## specific to this repo

- if you run into any cases where the app test harness doesn't match the expected/real behavior of openhost, stop and mention this so that we can fix the test harness - don't just make some workaround to the issue.
- if you run into cases where openhost itself doesn't behave as expected, also stop and mention this so we can open a PR there to fix upstream.
