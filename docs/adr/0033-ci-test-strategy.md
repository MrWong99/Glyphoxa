# CI / test strategy: keyless-by-default suite, build-tag-isolated heavy tests, tiered live

The default `go test -race ./...` stays keyless, deterministic, and fast on every PR — no Docker, no API keys, no audio libs required. Everything that needs an external dependency (Postgres, libopus/libdave, live vendor APIs) is isolated behind a build tag and run as a *separate* CI job or on a cron, never gating an unrelated PR. This is the gate that keeps small commits + tight reviews cheap.

## What this decides

- **Default PR gate (`ci.yml`, runs on every PR):** `go build ./...`, `go vet ./...` and `go vet -tags=record ./...`, `go test -race ./...`, and `golangci-lint` v2 (installed from source under the project toolchain — the official action pins v1, which can't parse the v2 config on Go 1.26). Must stay sub-minute-ish and require **no secrets and no Docker** — cassettes (ADR-0021) make LLM/STT deterministic, and provider adapters are unit-tested keylessly with `httptest`.
- **DB integration tests — the discriminating call:** the persistence layer's testcontainers-Postgres tests do **not** run in the default `go test ./...` path (that would break ADR-0021's "sub-second, free, every PR" contract). They are gated by a `//go:build integration` tag and run as a **dedicated CI job** with Docker available (`go test -race -tags=integration ./internal/storage/...`). Locally they also skip gracefully when no Docker daemon is reachable. Migrations are exercised here (goose up/down round-trip, ADR-0031).
- **CGO/audio builds (`-tags opus`, `-tags dave`, `nolibopusfile`):** a separate job installs libopus/libdave (`make dave-libs`) and runs `go build`/`go vet`/lint across the audio tag combinations so the live binary can't silently break. The codec is stubbed (`ErrCodecUnavailable`) in the default build, so the orchestrator suite stays CGO-light.
- **Live vendor tests (`-tags=live`, `-tags=record`):** unchanged from ADR-0021 — `record` regenerates cassettes deliberately on prompt/model changes; `live` runs ~5–10 canonical cases against real APIs on a nightly cron (`record-live.yml`) + pre-release, and its failures open a "vendor regression" notification rather than blocking PRs.

## Why

The sprint validated the pattern empirically: every component (LLM, Gemini, tool loop, codec, TTS tee) shipped with keyless, race-clean, deterministic tests that ran on every commit, and the expensive bits (real Discord+ElevenLabs+Gemini audio smoke) were a single coordinated manual run, not a gate. That is exactly the shape that makes "small reviewable diffs" affordable: a reviewer trusts a green default suite without provisioning Docker, keys, or audio libs. The only genuinely new gating question after the sprint was the persistence layer's testcontainers tests — and the answer is "tag-isolate + separate job," because folding a Postgres container into the default suite would silently violate ADR-0021's contract and slow every unrelated PR.

## Considered options

- **One suite, everything in `go test ./...`** — rejected. Testcontainers + audio CGO + (worst) live keys in the default path makes the every-PR gate slow, flaky, and secret-dependent; it recreates v1's "green tests, nothing reasons" rot and breaks ADR-0021.
- **Docker-detection skip instead of a build tag for DB tests** — partially adopted (used for *local* graceful skip) but not as the *CI* mechanism: an explicit `-tags=integration` job makes "did the DB tests actually run?" auditable, whereas silent skip-on-no-Docker can hide a job that quietly tested nothing.
- **Live APIs gate PRs** — rejected (already settled by ADR-0021): cost, latency, and vendor flakiness would mute the suite.

## Addendum (Sprint 2): the latency benchmark's two tiers and where they run

Sprint 2's benchmark harness (`pkg/voice/voicebench`, Epic C) adds a `//go:build bench` tag and clarifies a latent inconsistency in the Sprint-2 plan: §3.1 called the cassette bench a "default tier, no audio libs" while §5 said it measures real VAD inference + codec. Both cannot hold. Resolution, consistent with this ADR's keyless/CGO split:

- **`bench` tag is orthogonal to `opus`.** `//go:build bench` marks "this file is benchmark code"; `opus`/`dave` mark "audio CGO deps present." Keeping them separate lets the same bench files run with or without audio libs.
- **The real cassette bench is keyless-but-CGO.** It drives **real silero VAD + real codec** with **cassettes for the network providers** (STT/TTS/LLM — no keys, ADR-0021). So it is keyless (no secrets, fits the no-keys contract) but needs CGO, so it runs in the **existing audio/CGO CI job** invoked as `go test -tags "bench opus …"`, NOT in the default no-CGO PR gate. The default `go test -race ./...` never compiles the `bench` files, so the fast keyless default gate is untouched.
- **Two assertion modes, by tier (one source of truth with the A2 alerts):** the **cassette tier is a REGRESSION-DIFF** — replay is instant, so its spans are orchestration-only (~0) and an absolute SLO would pass trivially and mask a 10x regression; it compares each stage's p95 to a committed `baseline.json` and fails on a relative delta (`Report.CheckRegression`). The **live tier (`-tags=live`, nightly cron) owns the absolute EngineeringSLO** (≤1.2 s p50 / ≤2.5 s p95 on `response_latency`, via `Report.CheckSLO`). A cassette "baseline p50/p95" is therefore a plumbing/orchestration number, NOT the user-facing latency the Sprint-2 B-fixes are judged against — that judgment is a live-tier run.

---

**Amendment (2026-07-16, pion/opus + dave-go migration):** the `opus` and
`dave` tags are pure Go now (github.com/pion/opus, github.com/thomas-vilte/dave-go);
the audio CI job no longer installs libopus or libdave (`make dave-libs` is
gone) and the `nolibopusfile` companion tag is retired. The job itself remains —
it still owns the tagged builds, the opus-tagged tests, and the keyless
cassette benchmark — and the `dave` tag is now compiled there too, since that
costs nothing. References to "installs libopus/libdave" above are historical.

**Amendment (2026-07-16, #468 pure-Go Silero):** the Silero VAD's ONNX/cgo
binding is gone — the VAD is a bespoke pure-Go forward pass, so the entire
suite (cassette benchmark included) runs with `CGO_ENABLED=0` and CI needs no
ONNX Runtime download/cache. The audio job remains for wall-time isolation of
the tagged builds and the benchmark, not for any native toolchain. The fast
`test` job now also asserts the production binary links statically
("not a dynamic executable"), keeping the scratch image buildable.

**Amendment (2026-07-19, libopus outbound encoder — partial revert of the
2026-07-16 pure-Go amendment):** the `opus` tag is CGO again: the OUTBOUND
Opus encoder returns to hraban/opus (system libopus) because pion/opus's
encoder is below speech-quality parity (ADR-0034 amendment 2026-07-19);
inbound decode stays pion/opus. Consequences for the jobs this ADR governs:
the audio CI job reinstalls `pkg-config` + `libopus-dev` (as do the cassette
bench invocation and the live bench tier in `bench-live.yml`), and the
`nolibopusfile` companion tag is un-retired — it is mandatory alongside
`opus`, keeping hraban/opus from also demanding the unused libopusfile. The
fast gate's static assertion now builds the production binary as static CGO
(`CGO_ENABLED=1`, `-tags "opus dave nolibopusfile netgo osusergo"`,
`-extldflags "-static -lm"`) and still requires "not a dynamic executable".
The default keyless `go test -race ./...` PR gate remains CGO-free and
unaffected — the codec stays stubbed there.

**Amendment (2026-12-20, fast CI loops — shared Postgres template harness, sharding, caching, and path filters):**
As the test suite grew past 400 Postgres integration tests and 2,700 web tests,
end-to-end PR + `main` CI wall time reached 35–45 minutes. Five changes restore
a ~2–3 minute loop without weakening coverage:

1. **Shared Postgres harness (`internal/pgtest`):** instead of launching a fresh
   Docker container and re-applying all migrations per test, integration tests
   share one `pgvector/pgvector:pg17` server per test binary (or a single
   RAM-backed `tmpfs` Postgres container in CI via `GLYPHOXA_TEST_ADMIN_DSN`)
   and isolate every test with `CREATE DATABASE ... TEMPLATE <migrated>` (or an
   empty `CREATE DATABASE` for migration tests) plus `DROP DATABASE ... WITH (FORCE)`
   on cleanup. The `GLYPHOXA_TEST_DSN` override and loud `t.Skip` when Docker is
   absent are preserved.
2. **Sharding & build/test split:** `build-vet` and `static-check` run in
   parallel with 3-way sharded `test` (`core`, `voice`, `import`), `integration`
   shards into `storage`, `import`, and `rest`, and `web-build` (Vite SPA bundle
   for container embeds) is split from 2-way sharded `web-test` (`vitest`), so
   `image` and `e2e` start right after the ~5s SPA build instead of waiting on
   vitest.
3. **Tool & build caching:** `proto` caches `gen/` by `proto/**` + `buf*.yaml`;
   each Go job flavor caches its own `~/.cache/go-build` so non-race jobs never
   evict `-race` build caches; `lint` caches the compiled `golangci-lint` binary
   and `~/.cache/golangci-lint`; `Dockerfile` uses a BuildKit cache mount for
   `/root/.cache/go-build`.
4. **PR path filtering (full suite on `main`):** on `pull_request`, a fast
   `changes` job skips unrelated domain jobs (`buf`, `web`, `helm`, `audio`,
   `bench`, `container`) while `proto`, `build-vet`, `test`, `integration`, and
   `lint` always run. On `push` to `main`, every job runs unconditionally.
5. **Tree-SHA release gate (`release-image.yml`):** for single-commit PRs
   merged via rebase, `release-image.yml` accepts either a completed green
   `ci.yml` run for the tagged commit SHA or a completed green `ci.yml` run
   from this repository whose `head_commit.tree_id` matches the tagged commit's
   exact Git tree SHA.
