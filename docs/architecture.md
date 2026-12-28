# Architecture

rein is an agent framework for Go. A model by itself is just a function from text to text; everything around it (the loop, tools, context, persistence) is provided by the packages below. They sit side by side in the repository root, and dependencies point one way:

| Package | Responsibility | Depends on |
|---|---|---|
| `chat` | Model protocol and providers: messages, stream events, errors, structured output, middleware | none |
| `tool` | Tool interface, execution context, results, typed tools, toolset interface | `chat` |
| `agent` | The Agent definition (instructions, model, tools) and its decision loop; sub-agents as a tool | `chat`, `tool` |
| `tool/skill`, `tool/todo`, `tool/shell`, `tool/task`, `tool/history`, `tool/mcp` | Built-in tools: skills, checklist, command execution, background task management, lookup of compacted history, MCP servers | `tool` (`tool/history` also `session`) |
| `session` | Persistence model of sessions and messages, store interface, in-memory and file stores | `chat` |
| `runner` | Runtime: loads history per session, drives the Agent, persistence, queues, compaction, events | `agent`, `session` |

Putting it together: define some tools and toolsets → put them in an `agent.Agent` → hand the Agent and a store to a `runner.Runner` → call `Start` with a session ID. Without sessions you can call `Agent.Run` directly.

This document explains the design and the rules that span packages. The details of a type, option or provider are in its [Go documentation](https://pkg.go.dev/github.com/coldcoder126/rein).

## Modules

The repository holds several Go modules with one shared version. The root module is the core and depends only on JSON Schema libraries. Each of `chat/api/anthropic`, `chat/api/openai`, `chat/api/gemini`, `tool/mcp` and `chat/imageproc` is a module of its own carrying its SDK, so a user pulls only what they import; `examples` is a module that is not released.

The modules find one another through `replace` directives, which only apply inside this repository. `scripts/modules.sh` runs a command in every module (CI uses it), and `scripts/release.sh vX.Y.Z` sets the versions the modules require of one another and prints the tags to create, all on one commit: the root's `vX.Y.Z` and `<module path>/vX.Y.Z` for each sub-module. Between releases the sub-modules require `v0.0.0` of the others and only build inside the repository.

Unit tests never call external model services. Real API checks are the integration tests of `chat/api/*`, turned on with `REIN_INTEGRATION=1`; `agent` and `runner` are tested with fake models only.

## chat

`chat` has no agent semantics and can be used directly for anything that only needs model access. `Client.Stream` is the single entry point for model calls; `Complete` and `Collect` consume the stream into the final message.

- An assistant message's `Content` is an ordered list of blocks (text, thinking, tool calls) in the order the model returned them, restored unchanged on replay. The message also records the provider (the vendor), the API (the protocol), the model, the response ID and the usage.
- What a message points to is read-only once it is handed on: the bytes of its blocks (media `Data`, `Raw`, tool call `Arguments`, `File`) and what `Details` refers to. Code needing other content assigns new values. So `Message.Clone` copies the blocks but shares the bytes, and a message with images costs the same to copy as one without.
- `Options` are provider-neutral and mapped by each provider to its own API. The model is not one of them: a `Client` talks to one model, and another model is another `Client`.

### Stream events and errors

Events start with `start` and end with exactly one `done` or `error`. Text, thinking and tool call blocks come as paired start/delta/end events, while images and server tool records come whole. Every event carries the message accumulated so far, a live object only valid during the callback. Tool arguments are not streamed; `tool_call_end` gives the complete call.

Once the stream is established nothing is thrown: every failure, including cancellation, becomes a terminal `error` event whose message keeps the content generated so far. Errors are classified `*chat.Error` values, decided by HTTP status and headers; only context overflow and mid-stream errors need message matching.

Every provider produces events through `Builder`, which maintains these rules; `chattest.CheckStream` is the matching contract check.

### Structured output

`Options.Output` gives a JSON Schema. Each provider's constrained decoding is used when the model supports it; otherwise the provider writes the schema into the system prompt, and calling code stays the same. Results of both paths are validated locally by `ParseOutput`. `CompleteJSON[T]` is the usual entry point. Partial JSON parsing during streaming is not supported.

### Middleware

A `chat.Middleware` wraps a `Client` into a `Client`: logging, usage recording, retries and fallbacks all take this form. This layer knows nothing about runs or turns; wrapping that needs them belongs to `agent` middleware. `HTTPHooks` are for debugging at the raw HTTP layer.

### Media

A media block carries any content (images, PDFs, text files, audio, video) as inline data, a URL or a reference to an uploaded file, in user messages and tool results.

- The framework only passes media through: it does not download URLs, or convert or compress content. History is replayed every turn, so a rejected attachment or a dead URL makes every later request of the session fail; check uploads when receiving them, and run images through the optional `chat/imageproc` once, before they enter history.
- `ModelInfo.MediaInput` lists the types an endpoint accepts. Other media is replaced with a note before the request is sent, so a session with audio or video can switch to a model without them.
- An uploaded file (`FileRef`) spares long sessions from resending it every turn. It is used only when its scope matches the target's file store and it is not about to expire; otherwise the block falls back to its URL or data, or becomes a note. Keep a fallback when sessions may switch models or outlive the file.
- Images generated by the model are media blocks too. OpenAI and Gemini replay them; for models without `ImageOutput` they become placeholder text. Models that only have the Images API do not chat, so they stay outside `chat.Client`: an Agent uses `openai.Client.GenerateImage` through a tool.

### Replay normalization

`NormalizeForModel` runs before every provider request. It drops failed assistant messages, fills in missing tool results and drops orphan ones, and replaces media the model does not accept. Data private to the model that produced it (thinking, signatures) is replayed only to the same provider, API and model, and server tool records only to the same API.

### Deferred tools

A tool marked `ToolDef.Deferred` is sent with every request, but the model does not see it until it finds it through the provider's server-side tool search. The tool list stays fixed and loaded definitions are appended where the search result sits, so the prompt cache is kept. The search records come back as `server_tool` blocks and are replayed verbatim. Without tool search every tool is sent up front. Keep `Deferred` stable within a session, and do not remove a deferred tool the conversation has already loaded.

### Providers

Protocols, vendors and models are separate. `chat/api/*` holds one package per protocol. A vendor is an `Endpoint` of the protocol it speaks, and a `Model` is the one model a client talks to. Both carry a `Compat`, the list of what is missing compared with the full protocol as its current models speak it; a client lacks whatever either lacks, and the zero value lacks nothing.

rein has no table of models and ships no vendor presets: limits and gaps are the caller's configuration, and no request depends on matching a model name, so a new model never waits for a release and upgrading rein never changes the model you run. `Compat` holds facts, while what the caller wants (tool search variant, image generation) stays on `Config`. A model that declares no `MaxInputTokens` is never compacted.

**Anthropic** speaks the Messages API.

- Cache breakpoints go on the system prompt and the last block of the last user message, covering the tool definitions and the whole history.
- Claude 5 models bind thinking blocks to the conversation that produced them, so blocks replayed after the history changed (compaction, run-scoped context) fail a check. Requests ask the API to drop only those blocks by default; see `PrefixMismatch`.
- Models that cannot turn thinking off do not support forced tool calls.

**OpenAI** speaks the Responses API; there is no Chat Completions implementation.

- It is used statelessly (`store:false`), so replay relies on block signatures, which hold the reasoning items and item IDs.
- The system prompt goes in a leading developer message, since a prefix in `instructions` is never cached. The server caches by itself; `CacheRetentionNone` switches to explicit mode with no breakpoints. The framework sets no `CacheKey`, as on newer models it separates cache accounting rather than routing.
- With `Config.VideoReader` the model watches local videos in client mode: it asks for intervals, and the client reads them from the file and sends the request again within one `Stream` call, so the agent loop sees one assistant message. The `ffmpeg` package is such a reader. Server mode is not offered because the API rejects it alongside any function tool, which an agent nearly always has.

**Gemini** is built on Google's genai SDK, for the Gemini API and Vertex API keys. Vertex access with projects and credentials is not provided.

- Caching is implicit on the server, so `CacheRetention` has no effect.
- `ReasoningOff` is sent as asked and fails on models that cannot turn thinking off, such as Gemini 4; use `ReasoningLow` with them.

## tool

Writing a tool only needs the `tool` package. `tool.New[In]` creates one from a parameter struct, generating the schema and decoding the arguments.

- `Context` is a `context.Context` plus the run info, this call, and `Update` for reporting progress. Inside a sub-agent the session ID is the sub-task's own session, so tools that look up data by the user's conversation should use the root session ID.
- `Result.Content` enters the model context; `Details` is for the UI, logs and business and never does.
- A `Toolset` is a source of tools in bulk, such as skills or an MCP server. It is resolved once at the start of each run and may differ per session; the list stays fixed within a run so the prompt cache is not broken.
- Background tasks go through the `TaskManager` the runtime provides, found with `tool.TaskManagerFrom(ctx)`. Tools that need one implement `NeedsTaskManager` and are hidden without it.

## agent

An `Agent` is a definition that holds no session state, so the same Agent can run for many sessions concurrently. `Agent.Run` drives it to the end, taking the history so far as input. `agent.RunJSON[T]` decodes the final reply into `T`, giving the model one chance to repair an invalid one.

### Control flow

A run is a two-level loop. One iteration of the inner loop is a turn: inject pending messages, call the model once, and execute the tool calls it produced. After each turn, messages from `Input.Steering` are injected before the next model call; they never interrupt tools in progress. When the inner loop has nothing left to do, the outer loop takes messages from `Input.FollowUp` to decide whether to continue. The Agent keeps no queues itself; the runner provides both callbacks.

### End status and errors

`Result.Status` says how the run ended: `completed`, `max_turns`, `failed` or `aborted`. The error contract is the same for `Agent.Run`, `agent.RunJSON` and `runner.Run.Wait`: `error` is nil only on normal completion. A model failure returns a `*chat.Error`, cancellation the ctx error, and the turn limit `ErrMaxTurnsExceeded`, with `Result` still valid.

A failing toolset, middleware or event handler also returns an error, and `Result` may then be nil. After an event handler fails, no more events are emitted and no more tools start.

### Middleware

An `agent.Middleware` is a set of wrapping hooks; one concern (tracing, auditing, human approval) is packaged as one. By ownership there are three layers, from outside in:

- `runner.Config.Middlewares`: every run on that Runner, including the sub-agents it spawns. Steps every Agent must go through, such as approval and auditing, go here.
- `Agent.Middlewares`: that Agent only, not inherited by sub-agents. An Agent can only add its own behavior inside the runtime's.
- `Input.Middlewares`: a single run; the runner hooks compaction in here.

The hooks nest to match the structure of a run: `WrapRun`, `WrapTurn`, `WrapModel` and `WrapTool`. `WrapTurn` can end the run, replace the history, or recover a failed turn, which makes it the entry point for compaction. The messages middlewares may change are copies; what has already happened (`TurnResult.Turn`, events) is read-only.

`agent.SideCall` lets a hook make a model call that is not a turn, such as asking for a summary. The request is built exactly like a turn's, so it reuses the conversation's prompt cache; it does not enter history, emits no events and does not count as a turn.

### Tool execution

Look up the tool → validate the arguments → `WrapTool` → execute → cap the result size. Every tool call is guaranteed a result:

- A missing tool, invalid arguments, a tool error or a panic become error results for the model to correct.
- Only tools offered in the turn's request, after `WrapModel`, are executed.
- When the model output is truncated, none of the turn's calls run, and the model is asked to retry.
- After cancellation, calls that have not started get a "canceled" result, including those waiting in a middleware.
- All running tools are awaited before the run returns, except those that timed out. Tools should honor cancellation.

A batch runs concurrently unless one of its tools is `Sequential`. End events come in completion order, while results enter history in the model's call order.

### Sub-agents

`agent.SubAgentTool` lets the Agent hand sub-tasks to sub-agents in the background. The tool returns a task ID at once, and the result comes back to the main session as a notice.

- A sub-agent starts cold: it only sees the task written by the main Agent, and its final reply is all the caller sees. It cannot spawn sub-agents or other background tasks.
- The general sub-agent borrows the main Agent's model, options, tools and limits, but not its middlewares; specialized ones use their own definitions and are picked by name.
- Inherited tools are the same instances, so a sub-agent may call a tool at the same time as the main Agent.
- It depends on background tasks, so it is only offered to a main Agent run by the runner.

## Built-in tools

The ready-made tools live under `tool/`. Neither Agent nor Runner knows about them, and they can be replaced with your own. The sub-agent tool is the exception: it reads loop internals and lives in the `agent` package.

Background capabilities are split into starting and managing: each starts with its own tool (`sub_agent`, the background mode of `shell`), while listing and stopping go through `task`. Provide `task` with them; the framework does not add it.

- `skill`: the system prompt only lists the skill catalog, and the model loads instructions and resources when needed. A `Source` decides where skills come from.
- `todo`: a checklist passed whole on every call. The tool keeps no state; the current list is the latest successful call in the history.
- `shell`: runs commands through an `Executor` that must be given explicitly. `shell.Local` runs on this machine and is only suited to trusted environments: running commands hands the environment to the model.
- `task`: lists and stops the background tasks of the current session.
- `history`: looks up the messages the latest compaction replaced. It is opt-in, as its definition is part of every request.
- `mcp`: the tools of one MCP server as a toolset, built on the official Go SDK. A client is shared by all sessions and closed by the caller, and a server that cannot be reached contributes no tools instead of failing the run. Tool annotations are untrusted hints for approval middlewares. Resources, prompts, sampling, elicitation and the OAuth flow are not supported.

## session

`session` only describes what is stored and where; a storage backend only needs to depend on it.

- `Message` adds a role, visibility, source, kind and lifetime to the content, which is stored once in `ChatMessage`. `Source` and `Kind` belong to the business layer; the framework does not depend on their values.
- `Store` has four methods. `MemoryStore` keeps sessions in memory, and `FileStore` in JSON files for local, single-process use. `session/storetest` checks an implementation.
- `TailLister` is an optional interface to read a session from its latest summary, so a long session is not loaded from its first message.
- `session.Fork` branches a session, leaving the source unchanged; editing a message is a fork before it, then a run with the new input. It needs the store's optional `Forker`, with no fallback, as the copy must be atomic. The stored prefix never changes, so forking needs no lock on a running source.
- A session with a `ParentID` belongs to a sub-task; listings of the user's sessions should usually exclude it.

## runner

A `Runner` holds one Agent and one store and serves any number of sessions: different sessions run concurrently, and each has at most one run at a time. That only holds within one Runner instance; when several share a store, the caller must ensure it.

### Runs

`Start` returns a `*Run` as soon as the run has started, or `ErrBusy`. The run goes on in the background: it keeps the values of `ctx` but not its cancellation, so it does not depend on anyone watching it. The session is the address and the `*Run` is the handle: `Steer`, `FollowUp`, `Abort`, `Events` and `Wait` act on it, and `Current` finds the one in progress.

- Every occupation of a session is a run with its own events and result, including manual compaction and writing a background task result to an idle session.
- An empty input appends nothing and continues from history, for waking the Agent to handle task results written there.
- `WithModel` runs on another model than `Agent.Model`, compaction included, so one Runner serves every model.
- `WithContext` injects business context. By default it stays in the session, so history only grows and the prompt cache stays valid. The run scope is for large context that should not pile up; later runs are rebuilt without it, which rewrites the cache from that point and drops the thinking of the runs that had it.

`Shutdown` is for planned exits: it cancels runs, keeping what the model has written, stops background tasks, and waits until every result is delivered. Call it before shutting down the HTTP server that streams the events, each with its own timeout.

### When messages are stored

- The user message is stored before the run starts, and assistant and tool messages as each one ends. Every message carries the `RunID` it was written in.
- Steer and follow-up messages are stored when actually injected. Those canceled or not injected in time never enter history and come back in `Result.Pending`. There are two exceptions: messages the converter turns into nothing are stored at once, and task results not injected are stored when the run ends.
- A failed write is not tried again, as the store may have kept part of it. Check the history before sending such messages again.
- Failed or canceled assistant messages are stored, and left out when replayed to the model. History an interrupted process left with calls but no results is completed on replay, so the session can simply continue.

### Background tasks

Tasks of every kind (sub-agents, background commands) share one table on the Runner. They do not follow the run that started them: only the model's `task` tool, `StopTask` or `Shutdown` stops them.

- When a task ends, its result comes back to its session as a notice message hidden from the user. A running session gets it between turns. An idle one stores it, or starts a run with it when `TaskWake` asks for that.
- Each sub-agent runs in a child session whose ID is the task ID, so storing, replay and compaction work as in the main session and every message can be audited.
- `OnTaskStarted`, `OnTaskProgressed` and `OnTaskFinished` track tasks, called synchronously on the task's goroutine. An empty delivery in `OnTaskFinished` means the result could not be stored.
- Running tasks are lost when the process crashes. A business layer that records them with the callbacks can hand each one to `DeliverTaskResult` after a restart, so the session does not wait for it forever.

### Compaction

Long sessions run into the model's context limit. A `Compactor` is the strategy: given the messages in the context and the estimated usage, it returns a summary and where the kept part starts. The Runner decides when to call it: before each turn, once per run when a turn overflows the context, and on `Runner.Compact`.

- The default `SummaryCompactor` triggers above 80% of the limit, keeps the most recent messages worth about 20%, and never separates a tool call from its result.
- The summary reuses the conversation's prompt cache: it is asked for with a side call that continues the conversation as the model saw it. The conversation ends at the newest message before a turn, and otherwise at the last successful assistant message, whose input is cached and known to fit. Only a separate summary model gets a plain text transcript instead.
- Usage is estimated from the real usage of the latest assistant message, and later messages roughly by size. A model that declares no context limit is only compacted manually.
- The summary is stored as a session message, and history is built as the latest summary, the messages it keeps and those after it. The framework never deletes messages, so a UI can still show everything.
- A run reads the store once, when it starts, and is the only writer meanwhile; messages written by other means are seen by the next run.

### Events

A run's events are kept in memory with the `Run` and sent in order. `message_saved` is only emitted after the message is stored.

- `Run.Events` replays the run from its start and then follows it. Any number of receivers iterate at their own pace, and none holds up the run.
- `Runner.Subscribe` follows a session instead: the run in progress, then every later one, without missing any. It suits views that stay open.

Events live in the process that runs them: following a run from another instance, or after a restart, belongs to the business layer. Session trees, session-level key-value state, and pausing and resuming across processes are not implemented.

## Extending rein

The interfaces a user of the framework implements are kept minimal and do not gain methods: `chat.Client`, `tool.Tool`, `tool.Toolset`, `session.Store`, `runner.MessageConverter`, `runner.Compactor` and `shell.Executor`. They evolve in two ways only:

- A new capability is an optional interface in the same package, such as `tool.Sequential` or `session.TailLister`. The framework detects it with a type assertion and otherwise takes a path that is correct but may be slower. `session.Forker` is the exception: without it `session.Fork` returns `errors.ErrUnsupported`.
- Inputs and results are structs, and a new field's zero value means the previous behavior.

Constructors whose input usually comes from configuration (the model clients, `mcp.New`, `runner.New`) return an error. Tool constructors written inline in an Agent definition (`tool.New`, `shell.Tool`, `agent.SubAgentTool`) panic on a programming error instead.

A type that wraps one of these interfaces (a store with logging, a tool with metrics) hides the optional interfaces of what it wraps unless it forwards them.

## Experimental x

Packages under `x/` are not yet connected to `agent` or `runner`. They are not stable API and may change or be removed at any time. `x/notify` sends notifications to external channels such as Telegram and webhooks.
