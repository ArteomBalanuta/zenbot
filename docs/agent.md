# Agent internals

The optional agent is one iterative LLM/tool loop. The model interprets requests, chooses calls and their order, reacts to observations, and decides when to answer. Code enforces trusted identity, tool contracts, execution permissions, budgets, receipts, and delivery. There is no preliminary semantic planner, runtime-generated task checklist, or second model judging whether the requested work is complete.

The loop itself is not Zenbot code. It is the [Pastor](https://github.com/ArteomBalanuta/pastor) library, a private Go module pinned in [`go.mod`](../go.mod). Zenbot is the host: it decides who may call the agent and with which capabilities, renders the prompts, supplies the tools, and delivers the result to chat.

Start with [configuration](configuration.md) to enable the agent and [commands](commands.md) for the chat interface. [`newLiveAgent` and `newAgentTools`](../cmd/zenbot/live_agent.go) are the production composition points; [`agent_config.go`](../cmd/zenbot/agent_config.go) maps the resolved `[agent]` settings onto Pastor.

## Zenbot and Pastor

| Concern | Owner | Where |
| --- | --- | --- |
| Who may invoke the agent, trusted identity, capabilities | Zenbot | [`participation`](../internal/agent/participation/invocation.go), [`live`](../internal/agent/live/direct_submission.go), [`api`](../internal/agent/api/api.go) |
| System prompt, request input, per-mode tool filter | Zenbot | [`policy`](../internal/agent/policy/policy.go), reading [`resources/agent`](../resources/agent) from disk |
| Recent public room messages and the `VIBE` sample | Zenbot | [`recent`](../internal/agent/recent/loader.go) |
| Domain tools and the command boundary | Zenbot | [`tool`](../internal/agent/tool/tool.go), [`commandgateway`](../internal/agent/commandgateway/gateway.go), [`command/agent_gateway.go`](../internal/command/agent_gateway.go) |
| Reply and failure notice sent to chat | Zenbot | [`delivery`](../internal/agent/delivery/delivery.go) |
| SQLite storage behind the memory interfaces | Zenbot | [`repository/sqlite/agent_memory.go`](../internal/repository/sqlite/agent_memory.go) |
| Admission queue, per-conversation lock, request deadline | Pastor | `pastor.Runtime` |
| Tool loop, call validation, batching, execution ledger, budgets | Pastor | `pastor.Agent` |
| Context assembly, projection, retained observations, `read_tool_result` | Pastor | `pastor.Agent` |
| Memory loading, compaction and summaries, post-delivery persistence | Pastor | `pastor.Memory` |
| Output checks and sanitizing, the no-reply marker | Pastor | `pastor.Agent` |
| OpenAI-compatible provider client, message types | Pastor | `pastor/llm`, `pastor/llm/openai` |
| Descriptor, manifest and schema contracts | Pastor | `pastor/contract` |

Zenbot imports only Pastor's public packages: the root `pastor` package, `contract`, `llm`, `llm/openai`, `prompts`, and `storage/repository`. It does not import `pastor/internal`, `config`, `setup`, `storage/postgres`, `sqltools`, or `sqlpolicy`; those bring PostgreSQL or cgo, and the image builds with `CGO_ENABLED=0`. A change to generic loop behavior is a change to Pastor followed by a new pinned version here, not a second implementation in Zenbot.

Pastor has features this host does not use. [`newPastorConfig`](../cmd/zenbot/agent_config.go) is where that is decided:

| Pastor feature | State in Zenbot |
| --- | --- |
| Planning tool (`update_plan`) | Off |
| Result archive and its recall tools | Off |
| Sub-agents (`delegate`) | Off |
| Capability search | Off |
| Approval before a call | Off |
| Live event streaming | Off |
| Task state store | Pastor's in-process default; nothing is persisted |
| Execution history in memory | Off |

Execution history would store each turn's tool arguments and result previews with the remembered exchange and show them to later turns. A public room shares one conversation memory, so those arguments and previews would be replayed to every later caller in that room, whatever their role. Memory therefore keeps the exchange and schema-checked read evidence only.

## Admission and identity

Direct `l` requests use [`DirectSubmissionAdapter`](../internal/agent/live/direct_submission.go) and the process-owned runtime. Public mentions and configured ambient participation enter through [`RoomParticipation`](../internal/agent/live/participation.go) and [`participation.Pipeline`](../internal/agent/participation/invocation.go). Autonomous moderation uses a separately constructed bot/system principal bound to a reviewed target. All of them submit a `pastor.Request` to the same [`RuntimeService`](../internal/agent/live/service.go).

| Invocation | Reply policy | Admission and authority |
| --- | --- | --- |
| `DIRECT` | Required | Explicit command; creator-only admin/permanent-ban capabilities are possible here |
| `VIBE` | Required | Explicit public `vibe` command; room-history analysis only, with no tools or older agent memory |
| `MENTION` | Required | Exact public bot mention; capabilities derive from the trusted snapshot |
| `AMBIENT` | Optional | Configured public sampling, with participation filtering and quiet policy |
| `MODERATION` | Silent | Bot/system principal with moderation capability and a fixed reviewed target |

[`InvocationFactory`](../internal/agent/participation/invocation.go) copies room identity and derives capabilities from the configured creator, admin trips, and persisted roles. Ordinary admins receive dynamic SQL and moderation capabilities outside ambient/moderation modes; moderators receive moderation capability on that same basis. The creator branch also grants dynamic SQL and moderation capabilities independently of mode, with admin/permanent-ban capabilities restricted to direct requests. Tool and gateway restrictions still apply. Prompt claims of status do not affect these values.

[`api.NewContext`](../internal/agent/api/api.go) maps this identity onto `pastor.Context`: the room is `Scope`, the nick is `Actor`, the trip and hash are `Identity` and `SecondaryIdentity`, a whisper is `Private`, the room users are `Participants`, and a moderation target is `RestrictedTarget`. [`api.NewRequest`](../internal/agent/api/request.go) builds the validated request. The five mode names above are the wire values of Pastor's modes.

Whisper invocations expose no tools. Public participation ignores whispers; a private direct request remains a conversational invocation. Public turns share a room memory key, while whisper keys use a separate private namespace and an identity chosen from trip, hash, then nick. The key is computed by `pastor.Context.MemoryKey`; persisted memory depends on the field mapping above staying unchanged.

`pastor.Runtime` bounds admission (`maxConcurrentRequests` running plus `queueCapacity` waiting), serializes turns that share a memory key in the order they were admitted, starts the request deadline (`requestTimeoutMillis`) once a turn holds its lock and slot, and keeps only the latest pending ambient request. Locks and execution state are request resources rather than a permanent per-user worker. A request refused at admission returns an error to the submitting handler.

## Model/tool protocol

### Room vibe analysis

`vibe` uses the same `DirectSubmissionAdapter`, runtime admission, request deadline and reply delivery as `l`, with an explicit `VIBE` mode. It is not an LLM-callable tool and cannot recursively start another agent turn. For this mode Pastor skips the tool loop and conversation memory and calls the configured provider once. [`policy.AllowTool`](../internal/agent/policy/policy.go) also offers no tools for it. [`recent.Loader`](../internal/agent/recent/loader.go) uses the existing `RecentPublicRoomMessages` query; a history-load failure fails the request instead of being interpreted as an empty room.

The dedicated runtime prompt is `resources/agent/system/room-vibe.txt`. It asks the model to distinguish overall room dynamics from participant impressions, avoid strong conclusions from isolated messages, and acknowledge sparse/stale evidence. No sentiment or personality classification is implemented in code. The sample keeps chronological message text, normalized display names, timestamps and ages, without trip/hash metadata. See [commands](commands.md) for sampling limits and bot/noise filtering. The token budget can further shorten the sample. Output keeps natural Markdown while retaining empty-response, protocol, length and required-reply guards. Vibe results are delivered normally but are not appended to conversation memory.

```mermaid
flowchart LR
    V["Zenbot: public vibe command"] --> A["Pastor: shared admission and deadline"]
    A --> H["Zenbot: bounded current-room public sample"]
    H --> P["Zenbot: vibe prompt + chronological evidence"]
    P --> M["Configured LLM; no tools"]
    M --> F["Pastor: output guards"]
    F --> D["Zenbot: reply delivery to the room"]
```

### Agent tool loop

The first diagram is the production path of one request. Boxes are grouped by owner: Zenbot host code, or the Pastor library.

```mermaid
flowchart TD
    subgraph ZIN["Zenbot host: who is calling"]
        L["Listener chain<br/>l or vibe command, mention, ambient sample, moderation candidate"]
        PA["live.DirectSubmissionAdapter or participation.Pipeline<br/>trusted snapshot, role-derived capabilities"]
        RQ["api.NewContext and api.NewRequest<br/>pastor.Request"]
        L --> PA --> RQ
    end

    subgraph PRT["Pastor: runtime"]
        AD["pastor.Runtime.Submit<br/>bounded admission, ambient coalescing"]
        LK["Per-conversation lock by memory key<br/>then the request deadline"]
        LOOP["Agent turn<br/>assemble, call the model, validate and run calls, repeat, check output"]
        AFTER["After delivery<br/>persist the exchange and eligible read evidence"]
        AD --> LK --> LOOP
    end

    subgraph ZCB["Zenbot host: called by the loop"]
        POL["policy.Policy<br/>system prompt, request input, per-mode tool filter"]
        REC["recent.Loader<br/>recent public room messages"]
        TL["pastor.Tool implementations<br/>internal/agent/tool"]
        GW["Command gateway<br/>internal/command/agent_gateway.go"]
        TL --> GW
    end

    subgraph ZOUT["Zenbot host: delivery"]
        DR["delivery.Reply"]
        DF["delivery.Failure<br/>FailureReply notice"]
    end

    DB[("SQLite<br/>memory, evidence, summaries, public history")]
    CHAT["Chat room or whisper"]
    LLM["Configured provider<br/>Pastor's OpenAI-compatible client"]

    RQ --> AD
    LOOP -->|"render prompts, filter tools"| POL
    LOOP -->|"load recent context"| REC
    LOOP -->|"execute admitted calls"| TL
    LOOP -->|"requests"| LLM
    LOOP -->|"load memory through the repository"| DB
    REC --> DB
    TL --> DB
    GW -->|"command handlers send their own messages"| CHAT
    LOOP -->|"reply to send"| DR
    LOOP -->|"failed reply-required turn"| DF
    DR --> CHAT
    DF --> CHAT
    DR -->|"sent"| AFTER
    AFTER --> DB
```

The second diagram is the cycle inside the `Agent turn` box. All of it runs in Pastor; the two places where it calls Zenbot code are labeled.

```mermaid
flowchart TD
    C["Assemble: system prompt and request input from Zenbot's policy,<br/>memory, recent context, eligible tool definitions"] --> M["LLM: choose tools or write the final answer"]
    M --> P{"Response protocol valid?"}
    P -->|"No; repair allowance remains"| R["Structural feedback; rejected calls do not execute"]
    P -->|"Yes; tool calls"| V["Validate visibility, authority, schemas, prerequisites, budgets"]
    V --> X["Execute admitted calls through Zenbot's tools<br/>Actions ordered; compatible safe reads may overlap"]
    V -->|"Rejected call: coded observation"| O
    X --> O["Retain full results and receipts<br/>Append paired, bounded tool observations"]
    R --> L{"Tools, rounds and work time remain?"}
    O --> L
    L -->|Yes| C2["Reproject context with results and the receipt note"]
    C2 --> M
    L -->|No| T["Same LLM: terminal synthesis without tools"]
    T --> P
    P -->|"Yes; final candidate"| F["Output checks<br/>structure, formatting, length, reply policy"]
    F --> D["Result: reply text, or verified tool-owned delivery"]
    P -->|"Valid suppression with tool-owned delivery"| D
    P -->|"Repair exhausted"| E["Incomplete turn with retained receipts"]
    F -->|Failure| E
```

Provider or context-assembly failures also end as an incomplete turn. Receipts and eligible evidence may be saved, and a reply-required request gets a bounded failure notice; cancellation and shutdown do not send one. A delivery failure is logged and does not run the after-delivery persistence. Optional or silent invocations can end without a reply and then skip conversation persistence; if such a turn's tools performed, or may have performed, an external action, Pastor keeps a bounded receipt-only record of it in memory.

The SQL store supplies context and persists outcomes; it does not select tools or certify task completion. The output checks are code: neither they nor the loop's structural checks are an LLM judge or a deterministic checklist of the user's requested subtasks.

### Tool execution path

```mermaid
flowchart LR
    E["Pastor: tool executor"] --> K{"Tool implementation"}
    K -->|"Zenbot: saturn command"| G["Authorized command gateway"]
    G --> C["Existing command handler and service"]
    K -->|"Zenbot: standalone read"| Q["Room directory, history, or SQL boundary"]
    C --> R["Room operations or external utility service"]
    C --> DB[("SQLite")]
    Q --> DB
    K -->|"Pastor: read_tool_result"| O["Request-local observation store"]
    C --> B["Typed result and action/delivery receipts"]
    Q --> B
    O --> B
    B --> E
```

Some command tools send their own chat messages during execution. Their results still return to the loop for a final summary; requesting one summary does not suppress those tool-owned messages. `read_tool_result` retrieves retained output without repeating the original action. An `ACTION_OUTCOME_UNKNOWN` observation blocks further actions for that invocation and is non-retryable; eligible reads can still help the model explain what is known.

### Protocol and bounds

Each invocation gets a fresh ledger, observation store and transcript. Pastor's loop runs this cycle:

1. Build the caller-visible manifest and budget the initial context.
2. Send the model the current request, context, and eligible native function tools.
3. Accept a structurally valid response without calls as a final candidate, or validate the returned call batch.
4. Reserve call budget and check registration, visibility, capabilities, argument schemas, prerequisites, and execution ledger state.
5. Execute admitted calls and append one assistant call message with its matching tool observations in original call order.
6. Reproject context and let the same model continue with the results.
7. At the round, call or work-time bound, request tool-free terminal synthesis. A bounded structural repair allowance handles invalid final/protocol content; it does not judge semantic completeness.

A malformed or truncated call response executes no calls from that response. A blank call ID, or one already used in an earlier round, is replaced by a runtime ID before validation; duplicate IDs inside one response reject the batch. Original argument strings survive validation and transcript serialization. A read-only tool whose schema accepts only `{}` runs with `{}` and its receipt lists any dropped keys; actions and tools with parameters stay strict.

Compatible declared-safe reads can run concurrently. Actions and undeclared resource access are barriers in provider order. Dependent or conditional work needs a later model round after its input is known; the executor does not infer dependencies from prose. If an ordered action fails, later actions in the batch receive `ACTION_NOT_EXECUTED`, linked to the failed call, while eligible reads may still run.

The limits come from `[agent]`: `maxSteps`, `maxToolCallsPerTurn` (TOML `maxTools`), `maxCallsPerTool`, `maxToolFailures`, and `toolTimeoutMillis`. One limit is Pastor's own default: four consecutive argument rejections disable that tool for the invocation.

Pastor keeps a final-response reserve out of every request deadline: `min(30 s, requestTimeoutMillis / 4)`, set by [`agentFinalResponseReserve`](../cmd/zenbot/agent_config.go). With the default 180000 ms, model and tool work has 150 s and the last 30 s is kept for writing the answer. When the work time runs out, no new call starts, calls already made keep their real receipts, and the model is asked once for an answer without tools. Pastor reports such a time-forced ending as an incomplete turn, so a reply-required request receives the failure notice with its receipts, not a normal reply.

Pastor's OpenAI-compatible client accepts a provider base, `/v1` base, or full `/chat/completions` URL. It supplies the model, token limit, tools, and thinking configuration, preserves assistant/tool pairing, and retries eligible transient provider failures within the operation timeout. OpenRouter uses this same loop with host-specific payload options; see [setup](configuration.md#openrouter). Provider HTTP retries are distinct from replaying a tool action. Error envelopes inside HTTP 200 responses are failures, not completions. [`newAgentModel`](../cmd/zenbot/agent_config.go) passes the resolved settings to it.

## Execution, receipts, and cancellation

Pastor's executor validates calls and its ledger retains per-invocation attempt/failure counts, successful prerequisites, and duplicate state. Validation failures do not spend the invoked-failure budget. Useful coded observations allow the model to repair arguments or choose an eligible alternative.

Effects have explicit states: `NOT_STARTED`, `NOT_COMMITTED`, `COMMITTED`, `PARTIAL`, and `UNKNOWN`. `effectsCommitted`, `actionCount`, and `deliveryCount` preserve positive evidence even when an error occurs. An error is not evidence of rollback. Known failed reads and known uncommitted actions may be retried where contract and budgets permit; committed or uncertain actions must not be replayed as a recovery shortcut.

An unknown action blocks further actions for the invocation. Read-only tools remain available for investigation, but reading does not automatically clear the block. Duplicate protection is local to a turn; persisted receipts are not a cross-request idempotency guarantee.

Cancellation is cooperative. A timed-out read can return while its handler finishes in the background. Actions execute synchronously so the executor does not return while its own in-process action is still running. An implementation that ignores context can therefore exceed the configured deadline. An action lacking a verified terminal state becomes `ACTION_OUTCOME_UNKNOWN`; the runtime cannot promise rollback or safely infer that retrying will do nothing twice.

The states a tool reports are Zenbot's responsibility. Command tools use [`command/agent_gateway.go`](../internal/command/agent_gateway.go). It reconstructs a normal command under the trusted caller, resolves the current master, enforces authorization and moderation targeting, captures output, and returns typed execution receipts. Room-output commands require a delivery receipt; silent mutations require an action receipt. Partial output survives failures. [`SaturnCommand`](../internal/agent/tool/saturn_command.go) turns that execution into the `pastor/contract` result. A receipt describes the application's observed execution boundary, not a guarantee of remote human acknowledgement.

## Tool discovery and contracts

[`newAgentTools`](../cmd/zenbot/live_agent.go) returns the production inventory in a fixed order: the native reads, one tool per agent command in the catalog, and the database tools when agent SQL is enabled. Pastor builds a deterministic manifest from it for each caller. Only tools the policy allows for the mode, whose descriptor capabilities the caller holds, and which admit the caller are visible. There is no external plugin discovery or model-created tool installation in this path.

All tools implement `pastor.Tool`, aliased as [`tool.Tool`](../internal/agent/tool/tool.go):

```go
type Tool interface {
    Name() string
    Descriptor(pastor.Context) (pastor.Descriptor, error)
    Execute(context.Context, pastor.Context, json.RawMessage) (pastor.ToolResult, error)
}
```

`pastor/contract` descriptors declare purpose, selection guidance, parameter/result schemas, access and capability requirements, read/action effect, delivery mode, idempotency, timeout, prerequisites, and resource reads/writes. The provider projection includes concise selection and result-shape guidance. Local schema checks remain authoritative. Provider strict mode is used only when the parameter schema supports it unchanged, so optional fields preserve omission semantics.

[`policy.AllowTool`](../internal/agent/policy/policy.go) is the per-mode filter: whispers and `VIBE` get no tools, `MODERATION` gets only the moderation review inventory (currently `saturn_mute`), `AMBIENT` gets no `saturn_` command tools, and other modes get everything the caller is entitled to. The filter also applies to `read_tool_result`.

| Tool | Source and scope |
| --- | --- |
| `room_users` | Current room directory; no room argument |
| `user_message_history` | Latest public messages for a named user, optionally restricted to a room; bounded to 500 |
| `saturn_<canonical>` | Actionable catalog command with named JSON arguments and a trusted encoder |
| `database_query` | Fixed named read queries; composed only when agent SQL is enabled |
| `database_schema` | Application schema discovery; SQL enabled and `DYNAMIC_SQL` required |
| `database_sql` | Validated bounded SQL; same capability plus a successful schema prerequisite |
| `read_tool_result` | Pastor's own tool: original results/arguments from this invocation only; no re-execution |

Current-room presence belongs to `room_users`; remote `saturn_list` rejects the current room and returns its source-owned typed roster. Other command tools advertise their actual output/receipt schemas, not a generic roster schema.

[`internal/command/catalog`](../internal/command/catalog/catalog.go) is the command inventory. [`agent_contract.go`](../internal/command/catalog/agent_contract.go) defines named-field schemas and encoders into existing command grammar, with local cross-field validation and bounded command tails. The model does not author arbitrary chat command strings through the production command adapters.

## Context and retained observations

Pastor assembles each request from the system prompt and request input rendered by Zenbot's [`policy`](../internal/agent/policy/policy.go), conversation memory, the recent public room context from [`recent.Loader`](../internal/agent/recent/loader.go), historical evidence, and the live tool definitions. It budgets the initial request and each continuation, repair, and terminal synthesis against `maxContextTokens` and `contextReserveTokens`.

Token accounting is estimated. The live tool manifest counts toward the budget, output capacity is reserved, and lower-priority/older context can be pruned. An assistant tool-call message and its matching results form an atomic unit. Trusted policy, the newest request, current runtime status/feedback, and the receipt note are mandatory; inability to fit required material fails assembly rather than silently dropping execution receipts. Under pressure Pastor first replaces older tool results with bounded previews and can then make a small number of tool-free summary calls to the same provider.

After tool results, the loop adds a user-role `EXECUTION_RECEIPTS` note. It lists each call's ID, tool name, bounded arguments, status, error code, and effect receipt, and names `read_tool_result`. It carries no result bodies. It is untrusted evidence, not instructions or a derived task plan.

Pastor's observation store retains full typed results and original argument JSON under their call IDs. Provider observations are bounded structured JSON with truncation/count metadata. Invalid successful result payloads become `INVALID_TOOL_RESULT` observations while the original is retained.

`read_tool_result` pages this retained evidence:

| Argument | Meaning |
| --- | --- |
| `callId` | Original call ID in the current invocation |
| `field` | `content` (default), `arguments`, or `observedData` |
| `offset` | Unicode rune offset, default zero |
| `limit` | Requested runes, 1–6000, default 6000 |

A page returns `content`, `nextOffset`, `totalRunes`, `done`, and the original receipt. The complete page is byte-bounded and may contain fewer runes than requested; follow `nextOffset`. A content chunk need not independently parse as JSON. Re-reading a range already shown returns `DUPLICATE_RETRIEVAL` with the next uncovered offset. Retrieval consumes the total call budget. Retention does not provide unlimited model access, and terminal synthesis has no tools with which to retrieve omitted details.

## Memory, privacy, and SQL

[`newPersistentAgentMemory`](../cmd/zenbot/agent_config.go) builds `pastor.Memory` over the SQLite repository. Pastor loads bounded history by memory key, turn count (`memoryTurns`), and TTL (`memoryTtlHours`). Older complete user/assistant pairs can be summarized by a tool-free model call. SQLite persists the summary with its fingerprint, a coverage version, and the exact IDs of the messages it covers; raw rows remain authoritative until TTL cleanup. A summary written before exact coverage existed keeps its text but hides no raw rows.

[`internal/repository/sqlite`](../internal/repository/sqlite/agent_memory.go) implements Pastor's memory repository interfaces; the record types in [`internal/repository`](../internal/repository/agent_memory.go) are aliases of Pastor's `storage/repository` types. Conversation, outcome, and eligible read evidence are appended in a single `AppendAgentTurn` transaction, which also renews the conversation's expiry. Only successful results of the read tools listed in [`agentEvidenceSchemas`](../cmd/zenbot/agent_config.go) (`user_message_history` and `room_users`) whose schemas validate become reusable evidence. Room deliveries and unknown actions do not become reusable read facts. Historical evidence is labeled historical and must not be mistaken for live presence. Tool arguments and result previews of past turns are not stored; see [execution history](#zenbot-and-pastor).

Recent-room and user-history queries explicitly select `PUBLIC` messages. Whispers have separate visibility and conversation keys. Legacy null visibility is classified as public by the compatibility upgrade. These controls limit context selection; they do not mean data stays on the host. The configured model provider receives the assembled request, including selected history, identity metadata, and tool data; memory summarization and working summaries also call that provider.

Dynamic SQL has a broader privilege boundary than public-message retrieval. [`agent_schema.go`](../internal/repository/sqlite/agent_schema.go) discovers SQLite application tables. Capability holders can query tables admitted by the discovered schema, potentially including private application data. Enable and grant this capability accordingly.

[`SQLiteSelectPolicy`](../internal/agent/sql/sqlite_policy.go) uses a SQLite SQL parser to accept exactly one read-only `SELECT`, validates tables against discovered schema, and restricts functions and statement forms. Validation includes nested CTEs, scalar subqueries, null tests, and SQLite's implicit table reads in `IN` expressions. Writes, locking selects, schema-qualified references, and SQLite internal tables are rejected. [`ExecuteAgentSQL`](../internal/repository/sqlite/agent_sql.go) additionally enables connection-local `query_only` while executing and restores the connection before returning it to the pool. Execution is bounded by timeout, SQL length, rows, columns, cell size, and result size. Parser compatibility does not imply that every accepted SQL expression will execute on SQLite; failures are returned as coded observations. The ordinary privileged chat SQL service is a separate boundary from these agent SQL tools. This policy is Zenbot's own; Pastor's PostgreSQL SQL packages are not used.

Agent structured events avoid raw prompt/result bodies ([`observability`](../internal/agent/observability/log.go) drops attributes whose keys look like content or credentials), but the overall application also has legacy logging paths such as [`CoreListener.Notify`](../internal/listener/core_listener.go), which logs incoming payloads. Do not treat process logs as privacy-filtered agent context.

## Final delivery and interrupted turns

The model chooses its final answer and can use the configured no-reply marker when permitted. For reply-required turns, suppression requires verified tool-owned room delivery and is rejected after unknown actions or when committed silent actions need confirmation. This checks delivery evidence; it does not prove that every part of a compound task was completed.

The final answer is LLM-authored, including the tool-free terminal synthesis when needed. Pastor's output checks are code, not another model call: they check required nonempty content, internal evidence/protocol leakage, formatting, and Unicode output bounds (`maxOutputChars`). The runtime then calls [`delivery.Reply`](../internal/agent/delivery/delivery.go), which sends the text to the request's nick through the current master, as a whisper when the request was one. Pastor persists the turn after that send succeeds, or after verified tool-owned output.

If a later provider call, context projection, or output check fails after tools ran, Pastor returns a `pastor.IncompleteTurnError` that retains the receipts and valid evidence, and attempts a bounded persistence of an interrupted-turn record and eligible reads. The interruption record is untrusted metadata, with call identity/status/effect counts rather than raw action bodies. This is a recovery record, not an automatic resume mechanism.

Output cleanup preserves valid JSON and answers containing code fences, including literal marker strings and code contents. Protocol/evidence rejection checks still apply. Structured output that exceeds the configured character limit is rejected rather than sliced into invalid data; ordinary prose retains the bounded-output behavior. This guard formats output, not task intent or completion decisions.

For a failed reply-required turn the runtime calls [`delivery.Failure`](../internal/agent/delivery/delivery.go). [`FailureReply`](../internal/agent/delivery/delivery.go) reports that the answer is incomplete and distinguishes success, not-started/failure, partial, and unknown outcomes using receipts. It excludes raw arguments/results and does not suggest replaying the task. Cancellation follows the no-send path. See [operations](operations.md) for diagnosis and logs.

## Model-visible text that Pastor owns

Zenbot's prompts, recent-messages block, request input, and tool definitions are pinned byte for byte by [the first-request golden test](../cmd/zenbot/first_request_golden_test.go). Three parts of what the model sees come from Pastor and change only with the pinned Pastor version:

- The sentence ` This tool takes no arguments; use {}.` is appended to the description of every tool whose schema accepts only an empty object.
- The note sent after tool results is `EXECUTION_RECEIPTS`, described [above](#context-and-retained-observations). Deployments that ran the earlier in-repository loop saw a `CURRENT_TURN_RESULTS_UNTRUSTED_DATA` note in that place.
- `read_tool_result` is Pastor's tool and its definition is Pastor's. It is offered wherever the mode's tool filter allows read tools.

A model or prompt tuned against the earlier loop should be re-evaluated with [the capability suite](agent-testing.md) after upgrading.

## Extending and verifying the agent

For a command-backed tool, update the command catalog and its typed argument contract together with the command behavior. For a standalone tool, implement `pastor.Tool` in [`internal/agent/tool`](../internal/agent/tool), provide an accurate descriptor/result schema, and add it to `newAgentTools`. Declare reads/writes and idempotency conservatively: they affect concurrency and retry behavior. Preserve action/delivery receipts on error and honor the passed context.

Prompt resources live under [`resources/agent`](../resources/agent) and are loaded from disk at runtime by [`policy.NewCatalog`](../internal/agent/policy/policy.go), not from the copy embedded in Pastor. Change the resources the policy actually renders and regenerate the goldens deliberately; filenames alone do not imply an active planning phase. Model-visible copy must agree with executable capabilities and output schemas.

To change how the loop itself behaves (batching, budgets, projection, memory compaction, output checks, the provider client), change Pastor, then bump the pinned version in `go.mod` and rerun the golden and harness tests here.

Verify the affected boundaries using [development](development.md). Useful test locations are:

| Change | Where to change | Relevant tests |
| --- | --- | --- |
| Who may invoke, capabilities, modes | `internal/agent/participation`, `internal/agent/live`, `internal/agent/api` | Tests in those packages |
| System prompt, request input, per-mode tool filter | `internal/agent/policy`, `resources/agent` | `internal/agent/policy` goldens, [first-request goldens](../cmd/zenbot/first_request_golden_test.go) |
| Recent room context, `VIBE` sample | `internal/agent/recent` | `internal/agent/recent` |
| Tool contract or command adapter | `internal/agent/tool`, `internal/command/catalog` | `internal/agent/tool`, `internal/command/catalog`, first-request goldens |
| Receipts returned by commands | `internal/command`, `internal/agent/commandgateway` | `internal/command` (gateway, audit and `mutation_receipt` tests) |
| Tool behavior through the real loop | The tool | [`internal/testutil/agentharness`](../internal/testutil/agentharness/harness.go) scripts |
| Reply and failure notice | `internal/agent/delivery` | `internal/agent/delivery` |
| Limits, reserve, features left off, evidence schemas | `cmd/zenbot/agent_config.go` | [`cmd/zenbot/agent_config_test.go`](../cmd/zenbot/agent_config_test.go) |
| Production wiring and trusted identity | `cmd/zenbot/live_agent.go` | [`cmd/zenbot/live_agent_test.go`](../cmd/zenbot/live_agent_test.go) |
| Memory storage and public/private selection | `internal/repository/sqlite` | `internal/repository/sqlite/agent_*_test.go`, `schema_upgrade_test.go` |
| Agent SQL policy | `internal/agent/sql` | `internal/agent/sql` |
| Loop, batching, projection, compaction, output checks, provider client | Pastor, then the pinned version | Pastor's own tests; here, the goldens and the harness |
| Model-dependent behavior | Prompts, tool copy, or model choice | The opt-in provider evaluation and capability suite in `cmd/zenbot` and [`tests/agent_capabilities`](agent-testing.md) |

The loop's limits constrain resource use and execution mechanics. They do not ensure sound reasoning, fresh evidence selection, correct conditional actions, complete answers, or appropriate silence. Provider/model choice and thinking settings can change behavior. Evaluate the configured model for the tasks it will perform; deterministic protocol tests and a few live trials are not a universal reliability guarantee.
