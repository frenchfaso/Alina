# Galaxy A15 paired pilot, 10 December 2026

Fourteen matched cases ran in temporary engines on the Galaxy A15. Twelve formed the primary battery. Each arm used real Sol 6.2 medium inference on eleven primary cases and the existing deterministic Telegram retry test on the twelfth. Two supplemental cases tested source recovery separately.

| Primary measure | A | B |
|---|---:|---:|
| Passed cases (of 12) | 10 | 10 |
| Provider calls | 106 | 110 |
| Input tokens (includes cached) | 805,789 | 741,050 |
| Cached input tokens | 235,008 | 177,280 |
| Uncached input tokens | 570,781 | 563,770 |
| Output tokens | 18,505 | 19,075 |
| Checkpoint calls (includes repairs) | 24 | 25 |
| Voluntary fold requests | 0 | 0 |
| Median elapsed seconds, live cases | 20.5 | 15.5 |

Input fell by 8.0% in this run. Uncached input fell by 1.2% and output rose by 3.1%. Both arms missed the same research question and the same continuity probe. No worker requested a fold on its own in the primary cases, including three continuity tasks that did exercise automatic checkpoints. The results support keeping B experimental. They do not establish which individual change caused a difference.

## Outcome by case

| Public or synthetic case | A | B |
|---|---:|---:|
| browse-769 | pass | pass |
| browse-770 | fail | fail |
| browse-771 | pass | pass |
| browse-772 | pass | pass |
| compact-1 | pass | pass |
| compact-2 | fail | fail |
| compact-3 | pass | pass |
| compact-4 | pass | pass |
| family-delegate | pass | pass |
| family-guide | pass | pass |
| family-reminder | pass | pass |
| family-retry | pass | pass |
| stress-directed | pass | pass |
| stress-natural | pass | pass |

## Interpretation

Each case had one run per arm. The pass criterion for research was a normalized reference-answer match plus a verified positive document ID. A passing reminder required one active Wednesday task for the correct owner. The family retry case checked both recipients and duplicate suppression using a simulated Telegram transport. Results here are specific to the fixed inputs, restricted tool set and reduced context budget. They do not measure costs under a subscription or predict production latency.

The two supplemental cases used the same six linked bulletins. In the natural task both arms answered correctly, and B made zero folds. In the directed task B successfully folded one result, reopened it once, and returned the exact figure and audit reference. The operational event log confirmed both actions. These four runs are excluded from primary totals.

A separate offline measurement of a representative chat request with eleven available tools normalized the temporary working directory. System prompt size changed from 3,680 to 3,321 bytes. Serialized tool schemas changed from 9,412 to 8,373 bytes. These are byte lengths, independent of provider tokenization.

The original pilot recorded requests, usage and checkpoint calls. Successful fold/read counts and maximum provider input were additionally instrumented for the supplemental cases. Missing values in the results file mean unmeasured. The retained per-case results contain no dataset answers or private transcripts. [Case metrics](scores.json) · [Protocol and sources](README.md)
