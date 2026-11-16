# Gemini 3.8 Flash and Gemini 4 Carbon on hard prose — blind bench, 2026-11-16

**Question.** Both models have an OpenRouter `:batch` variant the converter can now use. Is either
worth choosing over `google/gemini-3.7-flash`, the best model measured so far
([four-model bench](four-model-bench-2026-08.md)), when the source text is hard?

**Verdict.** On this book, en→ru:

| comparison | pairs | decisive | result | sign test |
|---|---|---|---|---|
| `gemini-4-carbon` vs `gemini-3.8-flash`, round 1 | 250 | 102 | 60 : 42 (58.8 %) | p = 0.092 |
| `gemini-4-carbon` vs `gemini-3.8-flash`, round 2 (disjoint) | 230 | 100 | 61 : 39 (61.0 %) | p = 0.035 |
| — pooled | 480 | 202 | **121 : 81 (59.9 %)** | **p = 0.006** |
| `gemini-3.8-flash` vs `gemini-3.7-flash` | 250 | 96 | 43 : 53 (44.8 %) | p = 0.36 |
| `gemini-4-carbon` vs `gemini-3.7-flash` | 250 | 95 | 45 : 50 (47.4 %) | p = 0.68 |

- **Carbon beats 3.8 Flash**, replicated on two disjoint rounds. This is the only established gap.
- **Neither new model showed an advantage over 3.7 Flash.** Both comparisons against it are single
  250-pair rounds with about 95 decisive pairs — the size at which Carbon vs 3.8 Flash gave only
  p = 0.09 — so they do not show that 3.7 Flash is better, only that nothing here says it is worse.
- **Neither is cheaper in batch.** 3.8 Flash costs the same as 3.7 Flash ($0.375 / $1.875 per M
  tokens); Carbon costs 2.7× as much ($1.00 / $5.00).

So there is no reason on this evidence to move off `google/gemini-3.7-flash`; its batch variant is
`google/gemini-3.7-flash:batch`.

## Setup

**Book.** `build_hard_book.py` assembles one FB2 from mid-book slices (starting at 45 % of the text)
of five public-domain novels, one difficulty class per chapter. Mid-book on purpose: a famous
opening and its published translation may be memorised by the models and by the judge.

| class | source | what makes it hard |
|---|---|---|
| periodic | Henry James, *The Golden Bowl* | long suspended syntax |
| modernist | Virginia Woolf, *Jacob's Room* | fragments, free indirect speech |
| slang | P. G. Wodehouse, *Psmith, Journalist* | comic register, period American slang |
| irony | Saki, *The Unbearable Bassington* | epigram, understatement |
| dialect | Rudyard Kipling, *Captains Courageous* | eye-dialect, sea jargon |

596 sentences, 13,252 words (22 words per sentence).

**Arms.** One synchronous run per model with converter defaults (`--target ru --format v1`): the
arm's own glossary, hybrid alignment, no proofread pass. Each arm had its own copy of the book, so
no arm read another's glossary sidecar.

| arm | glossary terms | translate phase | lexcheck flags (of 587) | cost |
|---|---|---|---|---|
| `gemini-3.7-flash` | 111 | 18 s | 21 | $0.198 |
| `gemini-3.8-flash` | 100 | 23 s | 17 | $0.188 |
| `gemini-4-carbon` | 93 | 2 m 32 s | 17 | $0.520 |

Carbon's time includes 17 transient network errors (TLS handshakes while three arms ran at once),
so it overstates the model's latency. All three files validated with 0 empty sentences.

**Judging.** The standard harness: `prepare_pairs.py` (seed 1, sentences of ≥ 6 words whose two
translations differ, both presentation orders) → `judge_pairs.py` (a fresh `claude -p --model
sonnet` process per batch of 10) → `analyze_pairs.py`. A pair is decisive only when both orders
agree. 196 judge calls, none missing. Identical translations are excluded before sampling:
112 of 593 for 3.8 Flash vs 3.7 Flash, 45 for Carbon vs 3.8 Flash, 46 for Carbon vs 3.7 Flash.

## By class

Descriptive only — a class is a fifth of a sample, and five classes are five chances to see a gap.
Counts are decisive wins (`analyze_pairs_by_class.py`).

| class | Carbon : 3.8 Flash (pooled) | 3.8 Flash : 3.7 Flash | Carbon : 3.7 Flash |
|---|---|---|---|
| periodic | 36 : 22 | 9 : 17 | 16 : 14 |
| modernist | 14 : 9 | 5 : 8 | 4 : 7 |
| slang | 8 : 16 | 8 : 9 | 5 : 7 |
| irony | 39 : 15 | 9 : 13 | 12 : 15 |
| dialect | 24 : 19 | 12 : 6 | 8 : 7 |

Carbon's lead over 3.8 Flash comes from irony and long syntax; in slang 3.8 Flash was ahead.
Against 3.7 Flash, Carbon leads nowhere by more than two pairs.

## Why translations lost

The judge names the loser's defect. Share of each arm's lost judgements (two per decisive pair,
all four comparisons):

| defect | 3.7 Flash (176) | 3.8 Flash (348) | Carbon (262) |
|---|---|---|---|
| fidelity | 57 % | 56 % | 54 % |
| naturalness | 19 % | 17 % | 17 % |
| grammar agreement | 6 % | 7 % | 7 % |
| non-existent word | 2 % | 5 % | 3 % |

Fidelity decides more than half of every arm's losses and the mix is similar across arms. The labels
are the judge's own and were not verified, except one class: reading the five 3.8 Flash vs
3.7 Flash pairs that both orders labelled "non-existent word" against 3.8 Flash, two are real
non-words («неждется», «сухопав»), one is an archaism, one is a proper-name spelling, and one is a
judge error — «Ни в коем разе» for "Not on your life" is an attested colloquialism, yet it cost
3.8 Flash a decisive pair. The 5 % in the table is therefore an upper bound.

Examples, verbatim:

- irony, 3.8 Flash loses to 3.7 Flash (a verified non-word) — "…the hawk that dashes among the coops
  like a moss-trooper raiding the border…"
  - 3.7 Flash: …ястреб, который с ревом бросается на курятники, словно разбойник-мосс-трупер во
    время набега на границу…
  - 3.8 Flash: …ястреб, который неждется среди курятников, словно пограничный разбойник,
    совершающий набег…
- irony, Carbon beats 3.8 Flash (naturalness) — “Oh, well, I have some things to say to them that I
  daresay they will like to hear,” said Ada, with a thin laugh.
  - Carbon: «Ну что ж, мне есть что им сказать, и, смею полагать, им будет приятно это услышать», —
    произнесла Ада с натянутым смешком.
  - 3.8 Flash: — Ну, у меня есть что им сказать, что, осмелюсь сказать, им понравится услышать, —
    ответила Ада с сухим смешком.
- slang, Carbon loses to 3.8 Flash (collocation) — "And who but a bone-head thought he wouldn't?"
  demanded the third warmly.
  - 3.8 Flash: «Да и кто, кроме круглого дурака, думал, что он его не одолеет?» — горячо спросил
    третий.
  - Carbon: «А кто, кроме тупоголового, думал, что не отделает?» — горячо спросил третий.

## Limits

- One book, one language pair, one run per arm; only Carbon vs 3.8 Flash was replicated.
- The ≥ 6-word filter leaves the modernist class 24–34 pairs per comparison.
- A judge error can be decisive: both orders agreed on the «Ни в коем разе» pair above. Such errors
  should fall on every arm alike, but they were not audited beyond that one defect class.
- 57–62 % of pairs are ties or flip with presentation order, so 250 pairs resolve only large gaps:
  the two comparisons against 3.7 Flash cannot exclude a difference of a few points either way.
- The judge sees one sentence without context. Narrator gender, term consistency across a chapter
  and wordplay set up earlier are not scored.
- The slices are mid-book but the novels have published Russian translations; memorisation is
  reduced, not ruled out.
- Arms ran synchronously. A `:batch` run uses the same weights but sends no JSON mode; its output
  was not judged separately.

## Reproduce

```bash
A=bench-quality/.artifacts/hard-2026-11        # sources: pg4264, pg5670, pg2607, pg555, pg2186 in $A/src
python3 bench-quality/build_hard_book.py $A/src $A/hard.fb2
./convert $A/arm-<model>/hard.fb2 --model google/<model> --target ru --format v1 \
    --cache-dir $A/arm-<model>/cache --out $A/arm-<model>/hard.tbook
python3 bench-quality/prepare_pairs.py $A/arm-X/hard.tbook X $A/arm-Y/hard.tbook Y \
    --n 250 --seed 1 --min-words 6 --batch 10 --out $A/p-X-vs-Y      # round 2: --skip 250
python3 bench-quality/judge_pairs.py $A/p-X-vs-Y --model sonnet --jobs 5
python3 bench-quality/analyze_pairs.py $A/p-X-vs-Y
python3 bench-quality/analyze_pairs_by_class.py $A/p-X-vs-Y $A/arm-X/hard.tbook $A/hard.classes.json
```
