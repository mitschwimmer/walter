---
name: walter
description: Maintain, extend, test, debug, and release mitschwimmer/walter, the Go web chat harness with OIDC, llama.cpp or OpenAI Chat Completions, embedded browser assets, JSON persistence, Nix packaging, and OCI deployment. Use for changes or operational work in this repository.
---

# Walter

## Navigate and preserve invariants

Keep one Go process and the current cohesive `main` package; extract boundaries only for demonstrated needs. Use standard Go and browser APIs; keep the frontend free of a build step.

- Read `main.go` for startup, routes and API behavior; `config.go` for startup configuration and profile validation.
- Read `auth.go` for OIDC, in-memory sessions and CSRF. Preserve PKCE, one-use state/nonce, exact group matching, secure cookies and Origin checks. Never add an authentication bypass.
- Read `store.go` for per-user JSON. Keep one writer per data directory, atomic replacement, file/directory syncing, and recovery of pending replies before serving traffic.
- Read `inference.go`, `context.go` and `markdown.go` for upstream SSE, optional token counts and rendering. Preserve prompt/credential redirect rejection, separated reasoning disposal, cancellation, partial-answer persistence and bounded handoffs. Join request goroutines before returning.
- Read `diagnostics.go` and `recorder.go` before adding logs. Use `requestLogger(ctx)` and fixed diagnostic messages/attributes; never log prompts, tokens, URLs, user IDs or arbitrary error strings. Use `logFailure` at handling boundaries, including handled dependency failures.
- Read `web/app.js`, `web/sse.js`, `web/index.html`, `web/theme.js`, `web/oat.css` and `web/style.css` for the German UI. Walter has an independent visual identity; see [Walter design](references/design.md). Oat v1.0.0 remains a vendored technical base, not a shared visual theme. Keep frontend assets embedded and free of a build step. Preserve Walter's original horse SVG and layered colorful headline. Both `schnell` and `bedacht` are explicit submit buttons; Enter inserts a newline and must not submit implicitly. Starter questions populate an empty input without sending or replacing a draft. Store original Markdown, render assistant HTML on the server, and keep user text plain. Code and tables scroll horizontally rather than wrapping.
- Keep API and stored JSON compatible with existing clients and conversations. `done` means a complete reply was synced; a lost response requires reopening before retrying.

## Develop and verify

Run commands from the repository root. Use `nix develop` for the pinned Go/gopls, ko, Chromium, GCC and secret tools. Keep Helix and the preferred shell in workstation configuration; `hx .` can use the project’s gopls. Go owns the edit/test loop, Nix owns provisioning and packaging. Keep `GOTOOLCHAIN=local` in the development shell.

```sh
go test ./...
go test -race ./...
go vet ./...
go -C tests/browser test ./... -v
CGO_ENABLED=0 go build -trimpath -o walter .
```

Use real HTTP fixtures and temporary storage with the standard `testing` package. The `tests/browser` module uses the shared `github.com/archaic-work/visual-test/visualtest` library and Rod strictly in test tooling; never import it from Walter's runtime module. Run focused regressions while editing, then all Go tests and race detection when request lifecycle or shared state changes. For frontend changes, run the existing broad browser suite and the native Rod/Chromium scenarios described in [testing](references/testing.md). Reference UI states by their stable scenario IDs, and inspect changed-only PR screenshots against `main`. Use [historical validation](references/validation-history.md) only for prior evidence.
Report checks not run; fixture tests do not establish live OIDC/inference or proxy acceptance.

Build the native release using `nix build`; inspect `result/bin/walter`. Run `nix flake check` and `nix fmt -- flake.nix` for packaging changes. Keep `flake.lock` pinned; update `vendorHash` through Nix when Go dependencies change. Do not decrypt secrets in Nix or commit private keys.

## Branches and releases

Keep main as the stable release and visual regression baseline. Integrate
feature and fix PRs into develop; promote reviewed develop to main with a
release PR. Never merge unverified changes into main merely to update a
baseline. The CI candidate is the proposed merge revision; the baseline is
the exact main checkout (the PR base SHA for release PRs). Record both SHAs.

## Make common changes

- For configuration or profiles, update `config.go`, configuration tests and [configuration](references/configuration.md). Validate at startup and pass explicit values; keep SOPS outside application logic.
- For API/storage changes, update route and persistence tests, preserve user isolation and interruption semantics, and document compatibility decisions.
- For inference changes, test both backends, malformed/multiline streams, output limits, hidden reasoning, disconnects, write failures and final-save failures. Keep metadata optional for generation while recording actual dependency failures.
- For diagnostics changes, test silent successes, failure replay through debug exactly once, redaction, original record ordering/scopes, overflow, cancellation, panic propagation, concurrent isolation and late work.
- For UI changes, add or update the `tests/scenarios/*.json` manifests and Go browser assertions/fixtures in the separate `tests/browser` module. Keep scenario IDs stable and use the [visual review workflow](references/testing.md#named-scenarios-and-main-based-pr-reviews) for screenshot inspection; do not introduce frontend build dependencies.
- For dependency/toolchain changes, keep Go modules, Nix packaging and ko configuration consistent. Keep dependencies minimal and justify additions.

## Configure, debug and operate

Read [configuration and behavior](references/configuration.md) for environment variables, profile contracts, API/SSE semantics and trust boundaries. Mount secrets through the `_FILE` settings, restart after rotation, and never configure both secret sources. Run `go run .` only with valid OIDC/model configuration and the HTTPS proxy; there is no insecure development mode.

Read [operations](references/operations.md) for OCI releases, portable runtime and HTTPS proxy requirements, standalone Incus/Caddy examples, backup/restore and live acceptance. Use ko for daemonless OCI packaging; publish only tested, clean revisions and install by digest. CI is invoked manually by the operator on an external Tekton installation; GitHub hosts source and reviews only. The application-owned [CI check entry point](../../../ci/check.sh) defines the Go and browser checks; update it alongside test changes. Review existing test runs directly through the CI Evidence MCP connector using the [CI evidence retrieval workflow](references/testing.md#retrieve-ci-evidence-via-mcp); do not ask the operator to copy logs or screenshots that are already available. See [testing](references/testing.md) for the CI contract and the separate native Nix checks. The infrastructure owner manages checkout, execution isolation, pipeline definitions, publication credentials and deployment. Keep infrastructure configuration in its owning repository.

Inspect failed-request flight recorder output by request correlation, static route patterns,
fixed authentication/rejection reasons, and operation/error fields. Distinguish
session_expired from session_unknown (a restart or unknown cookie) and cookie_missing.
ID-token expiry is checked during OIDC login; local sessions use WALTER_SESSION_TTL. Successful requests are silent. Startup/background failures log immediately. The recorder retains a bounded prefix (32), rolling tail (80), and distinct failure evidence (16), plus an independent summary. Replay preserves capture order, original levels/times, build and request ID, bypassing the sink threshold. Report overwritten and aggregated records separately. `logFailure` explicitly marks request failure; WARN or ERROR level alone does not determine retention. Use only fixed event names and allowlisted values from `diagnostics.go`; groups and scoped attributes are bounded. Join request work before returning; a late logger call emits one correlated lifecycle error without reopening the buffer. The summary distinguishes application outcome, persistence, delivery, status and response bytes. Treat upstream finish reasons, DONE, byte counts and observed token usage as separate observations. Never infer token counts from text. Capture effective profile settings, successful request milestones, and aggregate streaming progress rather than individual chunks. Benchmarks and dedicated load/resource-budget studies are intentionally out of scope for this small deployment; keep functional bounds and race tests. Reopen a conversation to establish persisted state after uncertain delivery; investigate storage and restart recovery for pending replies after save failures. Keep detailed failure diagnostics free of conversation content and credentials.

Update this skill and its references whenever behavior, architecture, tooling or maintenance procedures change. Keep README and deployment entry points as links rather than parallel guides.
