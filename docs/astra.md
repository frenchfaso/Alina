# Model configuration

Alina defaults to Astra 6.3 with medium reasoning for chat, checkpoints,
workers and hosted search. Dreams use high. Provider capabilities were checked on
2026-12-11 against official documentation and the ChatGPT catalog using
protocol version 0.177.1.

| Setting | Default |
| --- | --- |
| `model` | `gpt-6.3-astra` |
| `context_tokens` | `272000` |
| Compaction trigger | strictly above 90%, or 244800 tokens |
| `reasoning_effort` | `medium` |
| `dream_reasoning_effort` | `high` |
| `checkpoint_reasoning_effort` | `medium` |
| Worker model / default effort | `gpt-6.3-astra` / `medium` |
| Hosted search effort | `medium` |
| `verbosity` | `low` |
| `model_timeout_seconds` | `600` |
| `search.default` | `openai` |
| `search.openai_model` | empty: `gpt-6.3-astra`, independent of chat |

The authenticated Codex catalog reports a 272000-token context window,
an 872000-token maximum and medium reasoning for Astra 6.3. Alina uses the
standard window by default.

Alina supports `low`, `medium`, `high`, `xhigh` and `max` for Astra 6.3.
Telegram offers only the supported request levels from the account catalog.
For GPT-6.2 and GPT-6.3 Astra, the reusable prompt leads `input` as a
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
actual cache counts are recorded when the backend returns them. Repeated
memory snapshots reference their last identical copy in the working context.
Compaction restores a full copy when needed. For streaming responses,
`model.finished.ttft_ms` measures the delay to the first nonempty text delta
when present. Only completed commentary items are used for early Telegram drafts.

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
on load to Astra 6.3. The old 32768-token default becomes 272000. Other selected
models and custom context budgets remain unchanged. An old subscription search
default becomes Astra 6.3 medium. Explicit API-key search models are preserved.
Loading does not rewrite the configuration file; setup/save persists it.

OpenAI search reuses the exact same `Auth` object as chat, including refresh and
account headers. Concurrent requests share one renewal; each waiting request can
cancel independently, and renewed credentials are saved before waking waiters.
A separately configured API key is an explicit public API
override with separate billing; errors never trigger a paid fallback.

## Evidence and limits

- [GPT-6.3 Astra model card](https://developers.openai.com/api/docs/models/gpt-6.3-astra)
- [GPT-6.3 migration and prompting](https://developers.openai.com/api/docs/guides/latest-model?model=gpt-6.3-astra)
- [Codex 0.177.1](https://github.com/openai/codex/releases/tag/rust-v0.177.1)
- [Codex model availability](https://learn.chatgpt.com/docs/models)
- [Reasoning continuity](https://developers.openai.com/api/docs/guides/reasoning#preserve-reasoning-across-calls)
- [Prompt caching](https://developers.openai.com/api/docs/guides/prompt-caching)

Catalog availability depends on the account. Large contexts were not benchmarked.
Request tests use a local HTTP fixture. Live checks of the model and hosted
search require Alina's own login.
No credentials from Codex or another application are imported.

Telegram `/model` and `/think` now obtain choices from the authenticated provider
catalog, cached per account. Personal selections override ordinary conversation
requests without changing these global defaults or dream effort; see
[model controls](operations.md#telegram-model-and-reasoning-controls).
