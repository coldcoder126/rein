# Changelog

Breaking changes and notable additions per release. Before v1 any release may break the API.

## v0.3.5 (2026-12-28)

### Breaking

- Anthropic: built on anthropic-sdk-go v2, which speaks API version 2026-10-21. `Options.Temperature` is ignored, as that version rejects sampling parameters; this also holds for compatible endpoints and older models. A stream that receives nothing for 5 minutes now fails.
- MCP: numbers in `structuredContent`, which goes to `Result.Details`, are `json.Number` instead of `float64`, so large integers keep their precision (go-sdk v1.9.1).
- Removed `chat.Float`: use Go 1.26's `new`, as in `Temperature: new(0.2)`.

### Changed

- Updated openai-go to v4.16.1, genai to v1.85.0 and golang.org/x/image to v0.49.0.
- Updated golang.org/x/net to v0.64.0 (GO-2026-7051, GO-2026-7052) and OpenTelemetry to v1.47.0 (GO-2026-6975), which the Gemini and Anthropic SDKs pull in.
- Long streamed replies no longer copy the whole block on every delta.
- `CompactResult.FirstKeptID` may not be the earlier summary: the messages that summary kept were lost without notice.

### Fixed

- `x/notify`: errors contained the Telegram bot token or the webhook URL. They no longer say more than canceled, timed out, failed, or the HTTP status.
- A background task's result that could not be stored was reported as delivered; `DeliverTaskResult` now returns the error, `OnTaskFinished` has it in `Task.Error`, and the delivery is empty for both. Steer / follow-up messages that could not be stored when injected come back in `Result.Pending` instead of being dropped.
- Queued messages and task results are no longer lost when the `MessageConverter` fails on them or converts them to nothing.
- A run that failed to store a task result while finishing returned an error with `Result.Status` still `completed`; it is now `failed`.
- Follow-up messages taken but not injected, for example at the turn limit, came back in `Result.Pending.Steer`; they are now in `Pending.FollowUp`.
- OpenAI: tool arguments cut short by the output limit could not be stored and failed the run. Every provider now clears invalid arguments and ends with `length`.
- The `ToolCall` of an Agent event is a snapshot; it was shared with the model stream, a data race.
- Middlewares changing the messages of a model request or `TurnResult.Messages` in place changed the caller's input and the run's result, a data race when runs shared them; both are now copies.
- An error from the Agent's event handler always stops the run: one returned to a tool's `Update` could be swallowed, and tools waiting their turn still ran.
- A tool call waiting in a middleware, such as for approval, no longer runs once the run is canceled or its event handler has failed.
- `agent.SideCall` in `WrapRun` before `next` sent a request without the system prompt and tools; it now returns an error.
- A run that a middleware ends with `StatusMaxTurns` returns `ErrMaxTurnsExceeded` instead of nil.
- `Run.Events` stops as soon as its context is done instead of handing over the recorded events first.

## v0.3.4 (2026-12-14)

### Added

- `chat.Options.CacheKey` is sent as OpenAI's `prompt_cache_key`; other providers ignore it.
- OpenAI: `CacheRetention` maps to `prompt_cache_options` (gpt-5.6 and later): `long` keeps the cache 12 hours, `none` neither reads nor writes it. Older models set `Compat.LegacyPromptCache`, where `long` is `prompt_cache_retention: 24h`.
- OpenAI: cache write tokens are reported in `Usage.CacheWrite`.
- OpenAI: audio is sent as `input_audio` (inline data or an uploaded file), for models with native audio input such as gpt-6.3-astra; models without it set `Compat.NoAudio`.
- `chat.LocalFile` refers to a file on the caller's machine by path; `chat.ModelInfo.LocalMedia` lists the types a client reads from such files itself, and other models get a note.
- OpenAI: `Config.VideoReader` lets models such as gpt-6.3-astra watch local videos through `video_read` in client mode: the client answers the model's reads within the same `Stream` call, and the calls and outputs are replayed as `server_tool` blocks. The `openai/ffmpeg` package provides a reader built on ffprobe and ffmpeg.
- `chat.Builder.Message` returns the message accumulated so far.
- `chat.ModelInfo.MediaInput` lists the media types an endpoint accepts, and `AcceptsMedia` checks one; media of other types becomes a note, so a session with audio or video can switch to a model without them.

### Breaking

- `chat.ModelInfo.SupportsMedia` is replaced by `MediaInput`; custom `chat.Client` implementations list the types they accept.
- Anthropic: audio, video and other types without a Messages API input become a note instead of failing with `invalid_request`.
- OpenAI: video becomes a note unless `Config.VideoReader` is set and the video is a local file; uploaded videos are not read.
- OpenAI: built on openai-go v4. A plain http `Endpoint.BaseURL` is rejected by `New` unless it is a loopback address or `Endpoint.AllowHTTP` is set, which sends the API key in clear text to relays without TLS.

### Fixed

- OpenAI: the system prompt is sent as a developer message instead of `instructions`, where it was never cached; on gpt-6.3-astra, multi-turn requests went from no cache hits to reading the whole previous prefix.

## v0.3.3 (2026-12-13)

### Added

- OpenAI: `Client.GenerateImage` makes or edits an image with the Images API, for image models such as `gpt-image-2` that do not chat; the `image` example gives it to an Agent as a tool.

## v0.3.2 (2026-11-19)

### Added

- Gemini: `Reasoning` `xhigh` and `max` ask for the `XHIGH` thinking level of Gemini 4 Hydrogen and Neon; models without it set `Compat.NoXHighThinking` and get `HIGH`.
- `chat.Options.Image` sets the aspect ratio and size tier (`1K` / `2K` / `4K`) of generated images: Gemini's `imageConfig`, or a standard size of OpenAI's `image_generation` tool (1:1, 3:2 or 2:3 at 1K, others fail with `invalid_request`).
- Gemini: `Compat.NoLowThinking` and `NoMediumThinking` for the Nano Banana image models; a rejected thinking level falls to the next lower one the model accepts, down to `MINIMAL`.
- Gemini: a response cut off with `CONTINUATION` is continued automatically (genai v1.79.1) instead of failing as a refusal.

### Breaking

- Gemini: every model but Gemini 4 Hydrogen and Neon (including 4 Argon and Carbon) must set `Compat.NoXHighThinking`; otherwise `xhigh` and `max` fail with 400.

### Fixed

- Gemini: draft images that Nano Banana draws while thinking are dropped instead of returned as a second copy of the final image.
- Gemini: requests to the Gemini API stay on `v1beta`; genai v1.79.1 defaults to `v1`, where older and preview models lack thinking, function calling and JSON mode.
- Gemini: media given by URL or as an uploaded file in a tool result is embedded in `functionResponse`; as separate parts after it, Gemini 4 rejected a request ending with that tool result ("Requests ending with a model turn are not supported").

## v0.3.1 (2026-11-17)

### Added

- `runner.Config.TaskWake`: a task result reaching an idle session can start a run with the result as its input (`ResultStartedRun`); results arriving meanwhile are injected into it, so tasks ending together wake the session once.
- `Runner.DeliverTaskResult` sends the result of a task the Runner is not running, such as one a restart cut off, back to its session like a task that just ended.
- `Start` waits while a task result is being written to an idle session's history instead of returning `ErrBusy`.
- `Runner.Shutdown` for planned exits: new work gets `ErrClosed`, runs in progress are aborted (keeping their output and queued messages), background tasks are stopped with the reason in `Task.Error` and delivered without waking, and `Subscribe` calls end once everything is stored.
- `chat.Error.RequestID`: refusals from the Anthropic and OpenAI protocols report the provider's request ID (the response header, else the message or response ID), shown at the end of `Error()`.

### Breaking

- `chat.Usage.Cost` is removed: nothing filled it, since the framework has no price table. Compute cost from the token counts, for example in a `UsageRecorder`.

### Fixed

- A failed run returns the model's own `*chat.Error`, keeping `Status`, `RetryAfter`, `RequestID` and the underlying error; it used to rebuild one from the kind and message only. A run a middleware ends as failed without a model error no longer panics or returns an empty error.
- Thinking from another model is dropped on replay instead of being turned into assistant text, which the new model could reject (seen as a refused compaction after switching from Opus to Sonnet).
- A task result that wakes a session is reported as delivered only once the woken run has stored it; when storing fails, the error reaches `Task.Error` and `DeliverTaskResult` instead of being lost.

## v0.3.0 (2026-11-16)

### Added

- `chat.ReasoningMax`, the highest effort: `max` on the Anthropic protocol (models without it set `Compat.NoMaxEffort`), `xhigh` on OpenAI's.
- `anthropic.Endpoint.Auth`: `AuthBearer` sends the key as `Authorization: Bearer` for endpoints that take it that way.
- `gemini.Config.MaxRetries`, as on the other protocols; 0 keeps the SDK's default of not retrying.
- `session.FileStore`: sessions as JSONL files in a directory, for local development and single-process use.
- `history.Tool(store)` (package `tool/history`): lets the model search and read the messages compaction replaced with a summary.
- A summary message records its compaction in `Message.Compaction`: the trigger, the estimated context before it and the tokens spent on the summary.
- `session.Compacted` returns the messages the latest compaction replaced; `Message.Transcript` renders a message as plain text.
- `session.Fork` branches a session at a user input, for editing a message, through the optional store interface `session.Forker` (implemented by `MemoryStore` and `FileStore`). `Session.ForkOf` / `ForkAt` record the origin, `Message.InputStartID` the business context stored with an input.
- Message IDs need only be unique within a session; `storetest.Run` checks this and, for a `Forker`, forking.
- `storetest.Run` checks that messages round-trip with every field replay relies on.

### Breaking

- **Content bytes are read-only.** `chat.Message.Clone`, `chat.CloneBlocks`, `session.Message.Clone` and `session.CloneMessages` copy the blocks but share the bytes of media `Data`, `Raw` and tool call `Arguments`, which nothing may write once handed on. Do not reuse a buffer after passing it as `Data`. The runner, `chat.Collect` and `MemoryStore` no longer copy media.
- **Compaction metadata.** `session.Message.FirstKeptID` moved to `Message.Compaction.FirstKeptID`, `session.SummaryMessage` takes a `session.Compaction`, and `runner.CompactReason` with its constants became `session.CompactionReason` (`CompactionAuto`, `CompactionOverflow`, `CompactionManual`). Stored summaries written with `first_kept_id` are not migrated.

- **Models are described by the caller.** A client talks to one model, set as a value on `Config.Model`, and the built-in table of Claude models is gone. Only `Name` is required: a model is taken to speak the whole protocol, and `Compat` lists what it lacks. `Compat` is the same type on `Endpoint` (every model of the service) and on `Model` (that model only); a client lacks whatever either lacks.

  | Before | After |
  |---|---|
  | `Config{Model: "name"}` | `Config{Model: Model{Name: "name"}}` |
  | `Config.MaxInputTokens` / `MaxOutputTokens`, `Endpoint.MaxInputTokens` / `MaxOutputTokens` | `Model.MaxInputTokens` / `MaxOutputTokens` |
  | `anthropic.ModelClaude*`, `openai.ModelGPT6Luna`, `gemini.ModelGemini*` | removed; write the name |
  | openai `Config{Reasoning: true}` | the default; models that do not reason set `Compat.NoReasoning` |
  | gemini 2.x detected by name | `Compat{NoThinkingLevel: true, NoMediaInToolResults: true}` |
  | gemini `Config{BaseURL: u, Vertex: true}` | `Config{Endpoint: gemini.Endpoint{BaseURL: u, Vertex: true}}`, like the other protocols |

  What the Anthropic client used to infer from the model name is now declared. Models that were configured by name need these to behave as before:

  | Model | `Compat` |
  |---|---|
  | `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-fable-*` | `NoDisableThinking` |
  | `claude-*-4-6`, `claude-*-4-7` | `NoThinkingBinding`, and `NoXHigh` for 4.6 |
  | `claude-*-4-5` | `NoAdaptiveThinking` |
  | `claude-3-*` | `NoAdaptiveThinking`, `NoToolSearch` |
  | other names (compatible endpoints) | `NoAdaptiveThinking`, `NoStructuredOutput`, `NoToolSearch` |

  Limits are no longer guessed either: without `MaxInputTokens` the runner does not compact history, and without `MaxOutputTokens` the Anthropic client sends `anthropic.DefaultMaxTokens` (32000) and the OpenAI client sends no limit.
- **`chat.Options.Model` is removed.** A request cannot pick another model; build another client and pass it as `agent.Input.Model` or `runner.WithModel`.
- **No vendor presets.** `anthropic.DeepSeek`, `openai.DeepSeek` and the `ModelDeepSeek*` constants are removed. Fill in an `Endpoint` yourself; the README lists the values for DeepSeek.

## v0.2.3 (2026-11-11)

### Breaking

- **Modules.** The model protocols, `tool/mcp` and `chat/imageproc` are modules of their own. Besides the core, `go get` each one you import, for example `github.com/coldcoder126/rein/chat/api/anthropic`.
- **`chat/provider` is now `chat/api`**, one package per protocol. Replace the import path.
- **Endpoints.** A vendor is an `Endpoint` of the protocol it speaks, set on `Config.Endpoint`:

  | Before | After |
  |---|---|
  | `Config{Provider: p, BaseURL: u}` | `Config{Endpoint: Endpoint{Provider: p, BaseURL: u}}` |
  | `deepseek.NewAnthropic(cfg)` | `anthropic.New` with `Endpoint: anthropic.DeepSeek` |
  | `deepseek.NewResponses(cfg)` | `openai.New` with `Endpoint: openai.DeepSeek` |
  | anthropic `TextOnly` / `BudgetThinking` / `UnsignedThinking` | `Endpoint.Compat.NoMedia` / `NoAdaptiveThinking` / `NoThinkingSignature` |
  | anthropic `PrefixMismatch: PrefixMismatchOff` | `Endpoint.Compat.NoThinkingBinding` |
  | openai `TextOnly` / `DisableStoreParams` / `DisableToolSearch` / `NoStructuredOutput` | `Endpoint.Compat.NoMedia` / `NoStoreParams` / `NoToolSearch` / `NoStructuredOutput` |

  The `deepseek` package is removed. `ModelInfo.Provider` and `ModelInfo.API` keep their values, so stored sessions replay as before.
- **Constructors return errors.** `anthropic.New`, `openai.New`, `gemini.New` and `mcp.New` return `(*Client, error)` instead of panicking.
- **Run context persists by default.** `runner.WithContext` stores its context in the session unless `Scope: session.ScopeRun` is set.
- A `runner.Compactor` gets `CompactInput.Messages` shared with the run and must not modify them.

### Added

- `session.TailLister`, an optional store interface for loading a session from its latest summary, and `session/storetest`, conformance checks for store implementations.
- A run reads the store once instead of before every turn.
- Deferred tools through the providers' server-side tool search (`chat.ToolDef.Deferred`).
- Claude 5 thinking blocks whose conversation changed are dropped by the API instead of failing the request (`anthropic.Config.PrefixMismatch`).
