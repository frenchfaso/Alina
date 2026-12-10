# Model configuration

Alina defaults to Sol 6.2 with medium for chat, checkpoints and workers,
max for dreams, and high for hosted search. Provider capabilities were checked on
2026-11-19 against official documentation and the ChatGPT catalog using
protocol version 0.170.0.

| Setting | Default |
| --- | --- |
| `model` | `gpt-6.2-sol` |
| `context_tokens` | `272000` |
| Compaction trigger | strictly above 90%, or 244800 tokens |
| `reasoning_effort` | `medium` |
| `dream_reasoning_effort` | `max` |
| `checkpoint_reasoning_effort` | `medium` |
| Worker model / default effort | `gpt-6.2-sol` / `medium` |
| Hosted search effort | `high` |
| `verbosity` | `low` |
| `model_timeout_seconds` | `600` |
| `search.default` | `openai` |
| `search.openai_model` | empty: `gpt-6.2-sol`, independent of chat |

The authenticated Codex catalog reports `context_window=500000`,
`max_context_window=872000` and default reasoning `low` for Sol 6.2. Alina
allocates 272000 tokens by default, with 872000 as the configurable upper bound
for this ChatGPT adapter. The public API model card lists a total window of
1050000 tokens and up to 128000 output tokens.

Alina supports `low`, `medium`, `high`, `xhigh` and `max` for Sol 6.2.
Codex's `ultra` is an orchestration mode. GPT-6 models in Alina use Responses
for function calling. For GPT-6.2, the reusable prompt leads `input` as a
`developer` message so it is eligible for prefix caching.
The adapter uses provider defaults for sampling, output limits, service tier
and cache lifetime.
Checkpoint effort is set on a separate request and cache key, leaving normal
turn settings stable. Raw output items, including encrypted reasoning and phase,
are replayed unchanged; usage/context accounting metadata stays local.

The prompt encourages completion of authorized work, reasonable assumptions,
proportional verification, concise replies in the user's language and English
internal writing. Variable context is appended to the working transcript so it
does not rewrite the cached prefix every turn. The implicit cache remains in use;
actual cache counts are recorded when the backend returns them.

Compaction uses measured usage when available plus estimated growth, not a
provider tokenizer. Original messages and encrypted items remain in saved JSON
transcripts; the searchable SQLite archive stores readable events. Checkpoint
input contains readable text, call arguments, results and source IDs, without
opaque encrypted items. Chunk size scales with the configured budget up
to 500000 bytes, avoiding the former fixed 48000-byte sequence of small calls.
The checkpoint targets 3500 UTF-8 bytes, with a hard limit of 6000. An oversized
draft up to 48000 bytes gets one shortening request containing only the draft,
not the full transcript; invalid or still oversized output retains the original
session. This avoids repeatedly replaying a large transcript for a small format
overshoot. A failed checkpoint does not
replace the working transcript. Measurements are invalidated after compaction.

`alina setup --advanced` exposes model effort, verbosity and context size.
For other global settings, use `alina config apply` with the daemon stopped;
ordinary quick setup preserves existing choices. `alina doctor` reports the
saved global settings; `doctor --live`, also while stopped, checks the configured
model and selected search provider. Telegram `/status` reports the person's
effective model and effort. See [configuration and diagnostics](operations.md).
Existing ChatGPT configurations using the retired POC `gpt-5.4` default migrate
on load to Sol 6.2; its old 32768-token default becomes 272000. Other selected
models and custom context budgets remain unchanged. An old subscription search
default becomes Sol 6.2 high. Explicit API-key search models are preserved.
Loading does not rewrite the configuration file; setup/save persists it.

OpenAI search reuses the exact same `Auth` object as chat, including refresh and
account headers. Concurrent requests share one renewal; each waiting request can
cancel independently, and renewed credentials are saved before waking waiters.
A separately configured API key is an explicit public API
override with separate billing; errors never trigger a paid fallback.

## Evidence and limits

- [GPT-6.2 Sol model card](https://developers.openai.com/api/docs/models/gpt-6.2-sol)
- [GPT-6.2 migration and prompting](https://developers.openai.com/api/docs/guides/latest-model?model=gpt-6.2-sol)
- [Codex 0.170.0 model catalog](https://github.com/openai/codex/blob/rust-v0.170.0/codex-rs/models-manager/models.json)
- [Codex model availability](https://learn.chatgpt.com/docs/models)
- [Reasoning continuity](https://developers.openai.com/api/docs/guides/reasoning#preserve-reasoning-across-calls)
- [Prompt caching](https://developers.openai.com/api/docs/guides/prompt-caching)

The catalog is evidence of configured capabilities, not a large-context live
benchmark or universal Plus/Pro entitlement. Request tests use a local HTTP
fixture; real model and hosted-search access still require Alina's own login.
No credentials from Codex or another application are imported.

Telegram `/model` and `/think` now obtain choices from the authenticated provider
catalog, cached per account. Personal selections override ordinary conversation
requests without changing these global defaults or dream effort; see
[model controls](operations.md#telegram-model-and-reasoning-controls).
