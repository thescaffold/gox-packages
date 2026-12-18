# ai

The provider-neutral AI runtime for Origine (TRD §6.2). Go, one module, packages:

| Package | What it is |
| --- | --- |
| `core` | Content blocks, `Message`, `ToolDef`, `Usage` and integer micro-USD cost, typed errors, JSON-Schema input validation, and the ports the host binds (`CredentialStore`, `UsageSink`, `ResponseCache`, `MessageStore`, `AgentStepStore`, `AgentToolCallStore`, `CancelToken`, `PromptStore`). Standard library only. |
| `llm` | `ProviderDriver`, request validation every driver shares, the stream event vocabulary and the `Accumulator` that turns events into a `ChatResponse`. |
| `llm/anthropic` | The Anthropic Messages driver: always streams, adaptive thinking, effort, strict and eager tools (eager input is validated client-side), refusals, cache hints, typed errors. |
| `llm/openai` | The OpenAI Responses API driver (not Chat Completions: only Responses returns reasoning a later turn can replay). Stateless (`store: false`); each reasoning item's id and `encrypted_content` travel in the thinking block's signature. |
| `llm/gemini` | The Gemini API driver (`streamGenerateContent` over SSE). Thought summaries become thinking blocks with their `thoughtSignature`; a signature on a function call or text part becomes an empty thinking block just before it, so a replay puts it back on that part. Tool schemas go as `parametersJsonSchema` (full JSON Schema). |
| `llm/deepseek` | The DeepSeek driver (Chat Completions). `deepseek-reasoner`'s `reasoning_content` becomes an unsigned thinking block and is never sent back (the API refuses it); text only. |
| `policy` | Tiers → model chains, retention and spend constraints, a per-provider circuit breaker and a failover `Router`. |
| `prompt` | Versioned templates with tenant overrides, override validation, and `WrapUntrusted`. |
| `agent` | The turn loop: tool dispatch, budgets, cancellation, loop detection, pause and resume. |
| `pgstore` | Postgres `UsageSink` (idempotent on the event id, with `UsageTotal`), `ResponseCache` (TTL, `SweepCache`) and `PromptStore`/`PromptVersionStore` (workspace override over the platform default; immutable, numbered versions; `Activate`). `database/sql`, any Postgres driver; call `Migrate` at boot. Tests need `AI_TEST_DB_URL`. |
| `testing` | A scripted fake driver, in-memory ports, and `RunDriverContract`, which every driver must pass. |

## Rules the code enforces

- **History is append-only.** There is no update or delete on `MessageStore`; thinking blocks and their signatures are replayed exactly as produced.
- **Nothing runs on unchecked input.** Every tool call is validated against its schema; a cut-off (`max_tokens`), refused or over-long turn never executes a call.
- **Money is integer micro-USD.** Cost rounds up once over the sum, so a call is never under-charged.
- **A zero-retention tenant never resolves Fable 5.1**, and frontier models stay off unless the spend policy allows them.
- **A worker can die at any write and the run resumes**: tool calls are recorded as started *before* they run, completed calls are reused, and a call whose outcome was lost is re-run only if the tool says that is safe (`ResumeSafer`).

## Writing a driver

Implement `llm.ProviderDriver`, call `llm.ValidateRequest` first, build the response with `llm.Accumulator`, and pass the contract:

```go
func TestMyDriver(t *testing.T) { aitesting.RunDriverContract(t, myHarness{}) }
```

The harness turns a provider-neutral `Scenario` (reply, provider error, stall) into whatever the driver needs, typically a fixture server. `llm/anthropic/harness_test.go` is the worked example.

## Not done yet

- The OpenAI, Gemini and DeepSeek drivers pass the contract against fixture servers written from each API's documented wire format; none has been run against the live API yet (no keys). `CountTokens` is offered by Gemini only.
- A harness whose provider returns reasoning without a signature (DeepSeek) implements `aitesting.UnsignedThinking`; the thinking text must still round-trip exactly.

- The Anthropic live smoke test (`TestLiveSmoke`) runs only when `ANTHROPIC_API_KEY` is set; the wire fixtures are written from the documented event format, not recorded from the live API.
- Server-side model fallbacks and the advisory `TaskBudget` are not sent to the API: their wire shape is not verified. Fallback is done client-side by `policy.Router`.
- Model capability rules in `llm/anthropic/catalog.go` (context window, output limit, which models accept effort) are conservative defaults to re-check against the API reference.
