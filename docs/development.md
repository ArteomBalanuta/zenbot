# Development and verification

## Prerequisites

Follow [local setup](getting-started.md#local-development): Go and Make.
SQLite is embedded through the Go module `modernc.org/sqlite`.

The pinned driver v1.58.0 bundles SQLite 3.53.4, including the upstream
[WAL-reset race fix](https://sqlite.org/wal.html#walresetbug). When upgrading,
verify the bundled SQLite engine version, not just the Go driver version.
Keep `modernc.org/libc` at the version required by the driver's `go.mod`:
the driver documents this dependency as fragile. Do not independently upgrade
it with a blanket dependency refresh. Re-run the SQLite concurrency tests,
SQL policy tests, full race suite, and Docker build after dependency changes.

The SQLite driver and `github.com/rqlite/sql` policy parser are pure Go;
`CGO_ENABLED=0` builds are supported. Race tests use Go's race instrumentation
and require a supported platform with its usual compiler tooling.

### Private module access

The agent loop is the Pastor library, `github.com/ArteomBalanuta/pastor`, pinned
to an exact version in [`go.mod`](../go.mod). It is a private GitHub repository,
so `go mod download`, `go build`, and `go test` fail without read access to it.
The module proxy and checksum database cannot serve it.

| Where | How access is supplied |
| --- | --- |
| Local `go` and `make` commands | Your own git credentials for github.com (SSH key or credential helper) for an account that can read the repository. The [Makefile](../Makefile) exports `GOPRIVATE` for the module; export `GOPRIVATE=github.com/ArteomBalanuta/pastor` yourself when calling `go` directly. |
| `make build` | Set the environment variable `PASTOR_READ_TOKEN` to a read-only token. Make passes it to Docker as the BuildKit secret `pastor_token`, which the [Dockerfile](../Dockerfile) reads for `go mod download` only. It is not written to an image layer. Without the variable the secret is not passed and the download fails. |
| CI | The repository secret `PASTOR_READ_TOKEN`. The [workflow](../.github/workflows/ci.yml) stops with an error before any build step when the secret is missing. Pull requests from forks do not receive repository secrets, so their runs fail there. Only the module download and the image build steps receive the token, it is never written to disk, and the Go module cache is not saved between runs, because a public repository's caches can be restored by pull requests from forks. |

Use a token limited to reading that one repository. Do not put it in `.env`,
`config.toml`, a Docker build argument, or shell history.

Zenbot imports only Pastor's public packages: `pastor`, `contract`, `llm`,
`llm/openai`, `prompts`, and `storage/repository`. The other Pastor packages
(`internal`, `config`, `setup`, `storage/postgres`, `sqltools`, `sqlpolicy`)
need PostgreSQL or cgo and must stay out of this build. To move to a newer
Pastor, change the version in `go.mod`, run `go mod tidy`, and rerun the golden
suites and the full tests; a difference in a golden file is a change to what
the model reads and needs review.

## Verification commands

```sh
make check
make compile
go test -race ./...
make build
git diff --check
```

`make check` runs formatting validation, `go vet`, and all ordinary tests.
`make compile` writes only the ignored `target/zenbot` binary. `make build` builds
the image without starting a bot. Neither a successful compile nor a Docker
image build proves successful operation against a real room/provider.

The [CI workflow](../.github/workflows/ci.yml) provisions Go, configures access
to the private Pastor module from the `PASTOR_READ_TOKEN` repository secret,
then runs checks, compilation, full race tests, the Python offline capability
suite, and a Docker build. Actions are pinned to commit IDs. It has read-only repository
permissions and does not start a bot or enable the live-provider evaluation.

For iteration, run the packages and tests relevant to your change:

```sh
go test ./internal/command -run TestLastOnline -count=1
go test ./internal/repository/sqlite -run TestPublicHistory -count=1
go test ./internal/agent/... -count=1
go test -race ./internal/agent/... -count=1
```

SQLite integration tests use real embedded databases in temporary directories;
they do not silently switch to a mock database. Tests can take minutes on slower
machines, especially with race instrumentation. Avoid concurrently launching
several full database suites unless the machine has sufficient resources.

Regression tests with names containing `audit`, `parity`, or `red` are retained
because they assert current behavior. Their names do not make them generated
output or unfinished experiments.

## Repository map

| Path | Responsibility |
| --- | --- |
| `cmd/zenbot/` | Process composition, startup, host supervision; agent composition on Pastor (`live_agent.go`, `agent_config.go`); first-request goldens; provider evaluation |
| `internal/config/` | TOML compatibility and validated configuration resolution |
| `internal/core/` | Connections, room state, lifecycle, replicas and operations |
| `internal/listener/` | Event chains and bounded remote-room snapshot workflows |
| `internal/command/` | Chat handlers, registry, authorization and agent gateway |
| `internal/agent/` | The host side of the agent; see the table below |
| `internal/service/` | Application services and external-service formatting |
| `internal/repository/sqlite/` | Storage, embedded schema and upgrades; Pastor's memory repository interfaces |
| `internal/testutil/` | Portable, isolated real-SQLite test setup; `agentharness` for scripted agent turns |
| `resources/agent/` | Runtime prompt templates and tool copy; ship with the binary |
| `tests/agent_capabilities/` | Python capability suite; see [agent capability evaluation](agent-testing.md) |
| `docs/` | Maintained user/operator/contributor references |

`internal/agent` contains no model loop. The loop, its ledger, context
assembly, memory compaction, runtime queue, output checks, and provider client
are in the Pastor module. The packages here are what Pastor calls or what
calls Pastor:

| Package | Responsibility |
| --- | --- |
| `api` | Trusted caller as `pastor.Context`; validated `pastor.Request`; capability names |
| `participation` | Mention parsing, ambient cadence and quiet policy, capability derivation, semantic moderation candidates |
| `live` | Room participation handler, direct `l`/`vibe` submission, message automation bridge, runtime service |
| `policy` | System prompt, request input, and per-mode tool filter as a `pastor.Policy`; loads `resources/agent/` from disk |
| `recent` | Recent public room messages as a `pastor.RecentContext`, including the `VIBE` sample |
| `tool` | Domain tools as `pastor.Tool`: `room_users`, `user_message_history`, `saturn_*`, database tools |
| `commandgateway` | Command execution result types and capability checks shared with `internal/command` |
| `delivery` | Reply and failure-notice callbacks for the runtime; `FailureReply` |
| `moderation` | Deterministic join and message monitors and their executors |
| `sql` | SQLite `SELECT` policy for the agent SQL tool |
| `room`, `routing` | Small shared types: room user snapshot, protected principals, request classification |
| `observability` | Structured agent log events without payload fields |

## Adding a command or tool

Start with the [command reference](commands.md) and [agent extension guide](agent.md).
The catalog owns command identity, aliases, roles, and command-tool contracts.
Add the concrete handler and production registration, then test both direct chat
and agent invocation where supported. A generic command placeholder is not an
implementation. Keep `l` out of the agent tool inventory to prevent recursion.

Use the shared command authorization and observation/delivery boundaries rather
than creating an alternate execution path. Preserve the original message text
through storage and transport; normalize only fields whose semantics permit it.
Nickname selectors and opaque trip/hash identifiers have different rules.

Test missing data, unavailable services, canceled operations, failed sends,
privacy, and ambiguous remote outcomes as well as success. Receipts describe
verified effects, not inferred intention. Never retry an uncertain state-changing
operation merely because the transport returned an error.

## Agent tests

Generic loop behavior (batching, budgets, projection, compaction, output
checks, the provider client) is tested in the Pastor repository. Tests here
cover the host side and pin what Zenbot depends on from the loop.

| What | Where | Notes |
| --- | --- | --- |
| Host packages | `go test ./internal/agent/...` | Identity mapping, participation, policy, recent context, tools, delivery, SQL policy |
| Tool behavior through the real loop | [`internal/testutil/agentharness`](../internal/testutil/agentharness/harness.go) | See below |
| First model request | [`cmd/zenbot/first_request_golden_test.go`](../cmd/zenbot/first_request_golden_test.go) | Golden files in `cmd/zenbot/testdata/first_request/` |
| Rendered prompts | [`internal/agent/policy/policy_test.go`](../internal/agent/policy/policy_test.go) | 60 golden files in `internal/agent/policy/testdata/` |
| Config mapped onto Pastor | [`cmd/zenbot/agent_config_test.go`](../cmd/zenbot/agent_config_test.go) | Limits, final-response reserve, optional features left off, evidence schemas |
| Production composition | [`cmd/zenbot/live_agent_test.go`](../cmd/zenbot/live_agent_test.go) and the other composition tests in `cmd/zenbot` | Tool inventory order, shared runtime, delivery through the engine |
| Tool inventory | `internal/agent/tool` | Which tools exist and what they declare |
| Command receipts | `internal/command` (`mutation_receipt_*_test.go`, gateway and audit tests) | Action and delivery receipts returned to the agent |
| Memory storage | `internal/repository/sqlite` (`agent_*_test.go`, `schema_upgrade_test.go`) | Pastor's repository contract over real SQLite; upgrade from schema 5 |
| Capability bridge | `cmd/zenbot`, driven by `tests/agent_capabilities` | [Agent capability evaluation](agent-testing.md) |

### The scripted harness

`agentharness.Run` builds a real `pastor.Agent` with a scripted model and runs
one turn. A `Script` names the tools, the trusted request, the tool calls the
model issues in each round, and the final answer. The `Outcome` holds the
result, every model request, the tool names offered on each request, and the
observation envelope the model received for each call (status, code, effect
state, counts, data). Nothing contacts a provider.

Use it when a tool's behavior depends on the loop: argument validation,
prerequisites, action ordering, what an `ACTION_OUTCOME_UNKNOWN` result does to
later calls, which tools a mode or a whisper is offered. Pass the production
policy as `Script.Policy` to test the per-mode filter; the default is a neutral
policy that offers every tool Pastor allows.

```sh
go test ./internal/testutil/agentharness -count=1
```

### Golden files

Two suites pin bytes the model reads.

`TestFirstRequestGolden` runs one turn through the production composition
(`newPastorConfig`, `newAgentTools`, the real policy and recent-context loader)
for seven callers and modes and compares the first model request: system
prompt, recent-messages block, request input, and every tool definition. Two
things are normalized before comparison: the clock-dependent `ageMinutes`
value, and the sentence Pastor appends to no-argument tool descriptions, which
is removed so the files hold Zenbot's own text.

`TestPolicyRendersGoldenFiles` renders the system prompt and request input for
every mode, for a creator, a moderator and a user, in the room and in a whisper.

A failure means model-visible text changed. If that was the intent, regenerate
and review the diff like code; it changes what every later request sends:

```sh
go test ./cmd/zenbot -run '^TestFirstRequestGolden$' -count=1 -args -update-first-request
go test ./internal/agent/policy -run '^TestPolicyRendersGoldenFiles$' -count=1 -args -update
git diff -- cmd/zenbot/testdata internal/agent/policy/testdata
```

Run both suites again without the flag afterwards. Do not regenerate to make
an unexplained failure pass: an unexpected diff after a Pastor version bump or
a catalog change is the finding.

## Prompt and provider changes

For multi-tool capability testing from Python, see
[agent capability evaluation](agent-testing.md). It separates offline harness
checks, real-model fixture evaluations, and opt-in read-only live chat tests.

Prompt files are loaded from `resources/agent/` on disk by
`internal/agent/policy`, not embedded; Pastor's embedded copy is not used. The
working directory is searched first, then the repository root derived from the
source path, which is how tests in any package find them. Keep these files
available from the process working directory when testing trimmed-path binaries.
Do not delete a prompt simply because its filename mentions correction: inspect
the policy's callers and resource tests first.

The normal suite uses local fixtures. A separate, opt-in provider evaluation
in `cmd/zenbot` contacts a configured model with synthetic conversations and
simulated tools:

```sh
ZENBOT_PROVIDER_EVAL=1 \
ZENBOT_PROVIDER_EVAL_CONFIG="$PWD/config.toml" \
go test ./cmd/zenbot -run '^TestProviderToolLoopEvaluation$' -count=1 -v
```

This can incur costs. It does not construct a live chat engine, database, or room
action handler. `ZENBOT_PROVIDER_EVAL_TEMPERATURE` optionally sets a value from 0
through 2; otherwise the provider default is retained. Use private ignored config,
not committed credentials. Do not enable this flag in ordinary CI. Provider
evaluation is evidence about the tested model/settings, not a universal guarantee
of semantic correctness. Keep raw transcripts/logs out of the repository.

## Documentation and release hygiene

Update reference documentation with the code that changes it. Avoid maintaining
duplicate schema files or command tables with conflicting semantics. Source links
should be repository-relative, not absolute developer-machine paths.

Before sharing, review `git status --short`, staged changes, ignored files, and
Git history for sensitive material. Test a clean checkout with only declared
dependencies. Do not copy `config.toml`, `.env`, `database/`, `target/`, or private
agent work directories into release archives. Select a project license before
describing a release as open source; this checkout currently declares none.
