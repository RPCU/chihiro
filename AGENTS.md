# AGENTS.md

Guidance for AI agents and contributors working in this repository.

## Golden rules

- **NEVER commit without explicit user confirmation.** Do not run `git commit`,
  `git push`, `git tag`, or any history-rewriting command unless the user has
  clearly asked for it in that turn. Staging for review is fine; committing is
  not. When work is ready, summarize the changes and ask before committing.
- Never introduce or hardcode secrets (client secrets, session keys, passwords,
  tokens). Secrets come from environment variables only.
- Match the existing commit style (gitmoji): e.g. `feat ✨:`, `fix 🐛 (scope):`,
  `refactor 🎨:`.

## Project overview

Chihiro is a Go web application that watches Kubernetes Cluster API (CAPI)
custom resources and exposes a dashboard to create, edit, and delete workload
clusters. More details on Chihiro's forms can be found here: https://banh-canh.github.io/posts/chihiro-forms/
Auth is OIDC; sessions are stored in Redis; the UI updates in real
time over WebSockets.


![Chihiro Illustration](./assets/chihiro-ui.png)

Module path: `github.com/Bealvio/chihiro`.

- Entry point: `main.go` -> `cmd/` (Cobra commands: `serve`, `debug`).
- HTTP server, routes, handlers: `internal/server/`.
- OIDC auth + session middleware: `internal/auth/`.
- Per-IP rate limiting: `internal/middleware/`.
- Cluster CRUD against CAPI: `internal/cluster/`.
- CAPI GVR discovery/resolution: `internal/capi/`.
- Cluster watch + WebSocket fan-out + per-user filtering: `internal/watcher/`.
- Kubeconfig generation (OIDC exec plugin): `internal/kubeconfig/`.
- Browser terminals: `internal/terminal/` (session pods, access check),
  `internal/server/terminal.go` (endpoints), `terminal/` (the program and image
  inside the pod), `web/static/js/terminal.js`. See "Browser terminals".
- Opt-in Sveltos add-on status (ClusterSummary watch): `internal/sveltos/`.
- Config: `config.yaml` (all keys overridable via `CHIHIRO_*` env vars).
- Frontend assets/templates: `web/` (`static/`, `templates/`).
- Branding images (logo, favicon): `assets/`.
- Kubernetes deployment manifests (kustomize): `manifests/`.
- Nix build definitions (binaries, OCI image): `nix/`.

## Tech stack

Go 1.27 (images), Gin, spf13/cobra + viper, go-oidc/v3, gorilla/sessions + websocket,
boj/redistore, redis/go-redis/v9, k8s.io/client-go (dynamic/unstructured).

## Build / test / verify

Run these before proposing changes are done:

```sh
go build ./...        # must succeed
go vet ./...          # must be clean
go test ./...         # must pass (tests live in internal/cluster, internal/kubeconfig, internal/capi, internal/sveltos)
gofmt -l .            # must print nothing (format before finishing)
```

CI also enforces:
- `gofumpt -d .` — stricter gofmt formatting (must produce no diff).
- `golines --max-len=160 . --dry-run` — max line length 160 chars.

Install both with `go install mvdan.cc/gofumpt@latest` and
`go install github.com/segmentio/golines@latest`.

### Nix build verification

After any change to `go.mod`, `go.sum`, or `nix/binaries.nix`, verify the
Nix build succeeds to catch `vendorHash` mismatches early:

```sh
nix-build nix/binaries.nix
```

If you see a `hash mismatch in fixed-output derivation` error, update the
`vendorHash` in `nix/binaries.nix` with the `got:` hash from the error
output. Do **not** commit a derivation with a stale hash.

## Conventions

- Structured logging via `log/slog` only. Do not use `fmt.Print*` or the
  standard `log` package for runtime logging.
- Never log secrets. Log usernames/groups/cluster names, not tokens or
  client secrets.
- Return generic error strings to clients (e.g. `"authentication failed"`);
  keep detailed errors in `slog.Error`. Preserve this pattern.
- Config access: prefer the `getEnvOrConfig*` helpers in `cmd/serve.go` and
  `viper.Get*`; env vars use the `CHIHIRO_` prefix.
- `allowed_origins` (config key `allowed_origins`, env `CHIHIRO_ALLOWED_ORIGINS`)
  is a comma-separated list of full origin URLs trusted for OAuth redirect host
  detection and WebSocket origin checks. It is validated by exact string match
  (no substring matching). Only add entries that are genuinely trusted external
  origins; never use wildcards.
- Kubernetes objects are `unstructured` maps — guard every type assertion with
  the comma-ok form (the codebase does this consistently; keep it).
- Authorization is enforced per handler (see `internal/server/handlers.go`):
  `RequireAuth` -> access check via `watcher.GetClustersForUser(user.Groups)` ->
  `canUserModifyCluster` -> per-field `fieldEditable` (the latter two live in
  `internal/server/server.go`). Any new mutating endpoint MUST replicate this
  chain. Do not trust client-supplied namespaces or groups without checks.
- `canUserModifyCluster` also rejects clusters with `ReadOnly: true` (label
  `chihiro.io/readonly=true`) unconditionally, before any admin/creator check.
  This cannot be bypassed — not by admins, not in devmode. A new mutating
  endpoint inherits this guard automatically if it funnels through
  `canUserModifyCluster`. Read-only clusters are visible (their kubeconfig can
  be downloaded) but never mutated by chihiro.

## Security notes (current state — review before changing)

Things that are correct and must not regress:
- OAuth `state` is random (crypto/rand), stored in session, verified, and
  expires after 5 minutes; session ID is regenerated after login (fixation
  defense).
- Session cookies are `HttpOnly` + `SameSite=Lax`; HSTS set only under TLS.
- Security headers (CSP, X-Frame-Options DENY, nosniff) applied globally.
- Request body capped at 1MB; auth/API endpoints rate-limited per IP.
- WebSocket `CheckOrigin` rejects empty/unknown origins; `sameOriginOnly` refuses
  changes requested by another site.
- **Changes go through `Manager.writer`**, which uses the user's ID token. Never
  write with `m.client` (Chihiro's own account), and never fall back to it.
- `lockdown.Apply` runs before anything is served: the process cannot start
  programs or write files afterwards. Do not add a feature that needs either.
- The CSP has no `'unsafe-inline'` for scripts. No `onclick=`, no inline
  `<script>`: add the action to `web/static/js/events.js` and use `data-click` or
  `onClick(action, ...args)`.
- Generated kubeconfigs intentionally omit the OIDC client secret — do not add
  it back into kubeconfig output. The cluster CA certificate (a public cert, not
  a secret) IS embedded as certificate-authority-data, retrieved from the CAPI
  `<cluster>-ca` (tls.crt/ca.crt), `<cluster>-kubeconfig`, or Kamaji
  `<cluster>-admin-kubeconfig` secrets (tried in order, under both the Cluster
  and control-plane base names). Keep this multi-source lookup. If the CA cannot
  be retrieved from any source, kubeconfig generation MUST fail loudly
  (`getClusterCAData` returns an error and `GenerateKubeconfig` propagates it) —
  chihiro never emits a kubeconfig without certificate-authority-data, so a
  transient or RBAC failure cannot silently downgrade TLS verification to the
  exec plugin / host trust store. Do not reintroduce silent omission.
- Cluster names validated against a strict regex before creation.
- Per-IP rate limiter entries are evicted when idle: `Cleanup(maxAge)` removes
  stale entries and `StartCleanup` runs it periodically (wired in
  `server.setupRoutes`, stopped via `Server.Close`). Do not reintroduce an
  unbounded limiter map.
- Session cookie `Secure` flag is config/TLS-driven (`CHIHIRO_SESSION_SECURE` /
  `session.secure`), auto-enabled when the OIDC redirect URL is HTTPS. Do not
  hardcode it back to `false`.
- WebSocket `CheckOrigin` (`checkWebSocketOrigin` in `internal/watcher`) uses
  exact host/origin matching, not substring matching. Keep it exact so values
  like `http://localhost:8080.evil.com` stay rejected.
- `allowed_origins` controls trusted external origins for both OAuth redirect
  host detection (`trustedRedirectHost` in `internal/auth`) and WebSocket
  origin checks. Entries are full origin URLs validated by exact string match.
  The configured OIDC `redirect_url` host is always implicitly trusted.
  Do not add wildcard entries.

## Browser terminals

Off unless `CHIHIRO_TERMINAL_IMAGE` (`terminal.image`) is set; an image without
a tag gets this build's commit, as CI builds both images together. Sessions are
pods in `CHIHIRO_TERMINAL_NAMESPACE` (default `chihiro-terminal`) of the
management cluster, which must exist with a deny-by-default NetworkPolicy, a
quota, and a Role giving Chihiro `pods` (get, list, create, delete) and
`pods/exec` (get, create) there only.

Keep these true:

- **The user's own ID token is the only credential.** It is stored in the Redis
  session, never sent to the browser, logged, put in a pod spec, argument or
  environment. Never fall back to Chihiro's own access.
- The button is shown only when the cluster, asked with that token
  (`SelfSubjectRulesReview`), grants something; opening a terminal repeats the
  check on the server. The token only goes to clusters using Chihiro's issuer.
- `pods/exec`, not `attach`: container output is collected in the logs.
- **Chihiro reads no Secrets when `cluster.ca_namespace` is set** (both live
  instances): cluster CAs come from published ConfigMaps. Never add a feature that
  needs `secrets` access; the CA Secrets also hold the private keys.
- **The session is as sensitive as the terminal.** Signing in always starts a
  session with a new ID, the whole session is stored encrypted (`internal/auth/seal.go`),
  cookies are Secure over HTTPS, and a terminal ends within 20 s of signing out.
- **No shell in the image.** The pod's only writable path is `/state` (in
  memory, 32Mi: sofka's state, kubectl's cache). `terminal/sandbox.go` puts the
  session under a Landlock rule that only lets `/bin` be executed, and refuses
  to start without it. Never add a writable path outside that rule.
  `terminal/` starts a fixed list of commands directly. Before adding one, check
  that it cannot start other programs or bring a shell; `build-busybox.sh` fails
  when busybox holds anything but the listed filters.
- Limits: 3 terminals per user, 30 minutes idle, 2 hours or the token's expiry.

`CHIHIRO_DEVMODE_TOKEN` gives the devmode user a token, to try terminals locally.

## Efficiency notes

- `internal/cluster/manager.go` re-lists all CAPI clusters on each limit
  validation and again in handlers. Acceptable at the configured small scale
  (max ~5 clusters) but avoid adding more redundant full-list calls in hot
  paths; reuse the watcher cache (`watcher.GetClusters`) where correctness
  allows.
- Kubeconfig generation polls for `controlPlaneEndpoint` up to 90s on a 3s
  interval — keep the bounded context; never make it unbounded.

## What NOT to do

- Do not commit or push without confirmation (see Golden rules).
- Do not create new files unless necessary; prefer editing existing ones.
- Do not weaken auth checks, CSP, cookie flags, or rate limits.
- Do not place secrets in `config.yaml`, code, logs, or kubeconfig output.
- Do not switch logging away from `slog`.

## Git workflow (branch -> PR -> CI -> validation)

When asked to ship a change, follow this sequence:

1. **Validate locally first.** Run `go build ./...`, `go vet ./...`,
   `go test ./...`, `gofmt -l .` (plus `gofumpt -d .` and
   `golines --max-len=160 . --dry-run`) until everything is clean.
2. **Ask for validation.** Summarize the changes and ask the user to confirm
   before any git write (see Golden rules). Never commit without that
   confirmation.
3. **Create a branch** off up-to-date `main`:
   ```sh
   git fetch origin
   git checkout main && git pull --rebase origin main
   git checkout -b <type>/<short-description>   # e.g. fix/session-refresh
   ```
4. **Commit** with the repo's gitmoji style (`feat ✨:`, `fix 🐛 (scope):`, ...).
5. **Rebase on main** (if `main` moved while working) and **push**:
   ```sh
   git fetch origin
   git rebase origin/main
   git push -u origin <branch>
   ```
   Never force-push to `main`; `--force-with-lease` on your own feature branch
   only, and only after asking.
6. **Open a PR** targeting `main` with `gh pr create --base main`, describing
   the what/why and how it was tested.
7. **Wait for CI.** Watch the checks until they finish:
   ```sh
   gh pr checks --watch
   ```
   All checks (`linting.yaml`, `ci.yaml`, and `nix-build.yaml` when it runs)
   must pass. If one
   fails, fix, commit, push, and re-watch — do not declare done on red CI.
8. **Ask for final validation.** Report the PR link and CI status back to the
   user and wait for their approval before merging. Never merge a PR unless
   the user explicitly asks for it.

## CI / CD

GitHub Actions workflows under `.github/workflows/`:

- **linting.yaml** — runs on PRs. Installs `gofumpt` and `golines`, enforces
  zero diff from `gofumpt -d .` and max line length 160 via `golines --dry-run`.
- **ci.yaml** — PRs and pushes to main: `go vet`, `go test`, `go build` with
  the setup-go module/build cache.
- **image.yaml** — pushes to main and tags: builds the `Dockerfile` and pushes
  `zot.rpcu.io/public/chihiro:<8-char SHA>` (plus `:<tag>` for tags), with the
  Go caches persisted across runs. Needs the `REGISTRY_USER` /
  `REGISTRY_PASSWORD` secrets (a zot push user). Deployment: OpenChoreo's
  `prebuilt-image` workflow (hestia) waits for that exact tag, then publishes
  the workload — keep the tag scheme in sync.
- **nix-build.yaml** — only when `go.mod`, `go.sum` or `nix/` change: builds
  `nix/oci.nix` (tests off; ci.yaml runs them) to catch a stale `vendorHash`.
- **push.yaml** — tag pushes (`*.*.*`) and manual dispatch: GoReleaser
  (`goreleaser.yaml`) cross-platform tar.gz archives with ldflags injecting
  `cmd.Version` and `cmd.Commit`.

Release artifacts are built with `CGO_ENABLED=0` for linux/amd64, arm64, arm.

## Dev environment

- `devenv.nix` provides Go, `golangci-lint`, and `air` (hot-reload) plus a
  local Redis on `127.0.0.1:6379`.
- Enter with `devenv shell` (or let direnv load `.envrc`).
- Run the server: `CHIHIRO_OIDC_CLIENT_SECRET=xxx CHIHIRO_SESSION_KEY=xxx go run . serve --config=config.yaml`.
