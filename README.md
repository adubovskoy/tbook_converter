# EPUB/FB2 → `.tbook` converter (Go)

Turns a standard `.epub` (or `.fb2` / `.fb2.zip`) into a **`.tbook`** archive
for the Reader app: every sentence gets a translation **and word-level
alignment**, so the app shows the full-sentence translation with the tapped
word highlighted — fully offline.

## Install

Prebuilt binaries for Linux, macOS and Windows are on the
[releases page](https://github.com/adubovskoy/tbook_converter/releases):

- **`tbook-converter-*`** — the [desktop app](#desktop-app-gui), one binary per platform. It
  embeds the CLI: `tbook-converter convert <args>`. On Linux it needs GTK4 and WebKitGTK 6.0
  installed.
- **`tbook-tools-*`** — `convert`, `tbook-validate` and `tbook-migrate` as static binaries
  without GUI libraries, for headless machines.

Release binaries work without the `tools/` scripts: alignment falls back to the LLM until the
[local word aligner](#local-word-aligner) is set up, and the lexicon drift check is skipped until
lexicons are fetched (`LEXICON_DIR`, or `--lexicons <dir>`; the desktop app fetches them itself).

## Quick start

```bash
cd converter
go build -o convert ./cmd/convert

# One-time setup
cp .env.example .env            # put your OPENROUTER_API_KEY in it
tools/embalign-setup.sh         # free local word aligner (LaBSE, CPU)
tools/fetch-lexicons.sh en-ru   # dictionary for the free drift check

# Convert (English → Russian by default)
./convert book.epub -o book.tbook

# Other languages; add (or replace) a language in an existing .tbook; preview only
./convert book.epub -s de -t ru -o book.tbook
./convert book.tbook -t en
./convert book.epub --dry-run
```

No further flags needed — **the defaults are the measured optimum**
(see [the speed report](https://github.com/adubovskoy/tbook_converter/issues/2)): a 200k-word novel converts in
**~15 minutes for ~$1.30** on the default `google/gemini-3.1-flash-lite`.
Runs are resumable: interrupt and re-run to continue from the cache; a
fully-cached run assembles offline without an API key.

A plain run does, in order:

1. **Parse + segment** — chapters, images, tables, footnotes, emphasis
   preserved; front/back matter skipped; sentences tokenized with rune offsets.
2. **Glossary** (~8 extra calls, under $0.02) — recurring terms + proper nouns,
   enforced in every batch so names stay consistent. Built from two sources:
   one call over a 200-sentence sample (the only thing that finds ordinary words
   the book uses in its own sense — a `stack` that stores a mind), plus **local
   frequency mining** of the whole book for names and invented terminology,
   whose candidates one render call filters and translates. Up to 300 entries;
   a 15k-sentence novel needs ~200. Characters may carry a
   `[male]`/`[female]` tag so verbs and adjectives agree with them in languages
   that mark it — `--no-glossary-gender` turns that off. `--no-glossary` skips
   the whole pass (also needed to reuse caches made before glossary became the
   default). The glossary is written to `<out>.glossary.<src>-<tgt>.json` next to
   the output and reused verbatim on every later run of the same book and
   language pair — edit it by hand (or run `--only-glossary` first, see below) to
   control how specific terms/names are rendered before translating. Editing it
   moves the cache namespace, so the affected sentences are re-translated.
3. **Translate** — batches of 16, 32 requests in parallel.
4. **Align** — free local LaBSE word alignment (`hybrid` mode); the ~4% of
   sentences the quality gate rejects are re-aligned by the LLM. Without the
   embalign setup the run falls back to full LLM alignment with a notice.
5. **Lexcheck** — free offline dictionary drift check; flags go to
   `<out>.lexflagged.json`.
6. **Assemble + validate** — structure, offsets, and alignment coverage.

### Local word aligner

The free align pass is a Python sidecar (`tools/embalign.py`, LaBSE on CPU; the model downloads
~1.8 GB on first use). From a checkout, `tools/embalign-setup.sh` creates `.venv-embalign`, which
`convert` picks up when run from the repo root. Release binaries ship without `tools/`, so point
them at a checkout explicitly (Linux/macOS):

```bash
git clone https://github.com/adubovskoy/tbook_converter && tbook_converter/tools/embalign-setup.sh
export EMBALIGN_PYTHON=$PWD/tbook_converter/.venv-embalign/bin/python
export EMBALIGN_SCRIPT=$PWD/tbook_converter/tools/embalign.py
```

On Windows create the venv by hand (`python -m venv`, then install `torch` from the CPU index plus
`transformers numpy`, as the script does) and set the same two variables. Without the aligner, a
run prints *Embedding aligner unavailable* and aligns with the LLM instead.

Near-free alternative: `./convert book.epub --provider gonka` sends batches to
the [Gonka](https://gonka.ai) decentralized compute network via the
[proxy.gonka.gg](https://proxy.gonka.gg) gateway (OpenAI-compatible; set
`GONKA_API_KEY`). Pricing is ~$0.0001 per 1M tokens — a whole book costs a
fraction of a cent.

**Which models the gateway serves changes, on the scale of hours**, and
`/v1/models` is not authoritative in either direction — only `/chat/completions`
is. A `404 model_not_found` prints the served list from the gateway's own reply
and stops the run rather than retrying. As of **2026-09-19**
(`bench-quality/reports/gonka-models-2026-09-19.md`):

| model | state |
|---|---|
| `deepseek-ai/DeepSeek-V4-Flash-0731` | **the default.** Does not reason at all, so its batches fit the gateway's 120 s router deadline: 91.7–100 % request success in every probe cell, p50 3.6–8.7 s per batch of 8. It also returned a whole batch in fluent Chinese, twice — hence the guard below. |
| `MiniMaxAI/MiniMax-M2.7` | the fallback. Always reasons (~3–4× slower); use `--batch-size 4`. |
| `zai-org/GLM-5.3-Flash` | unservable: unbounded reasoning misses the deadline even at one sentence per request. |
| `moonshotai/Kimi-K2.6` | the previous default, and the model every gonka quality number in these reports describes — `404` at every probe since 2026-09-17. |

Gonka defaults, all from that probe and all overridable by flag or env: batch 8,
concurrency 8 (the gateway's concurrency budget is **shared** across its
clients, so 32 buys nothing and only raises the 429 risk), 3 retries,
`REQUEST_TIMEOUT_SEC` 60 (the edge router cuts at ~120 s regardless, so past
60 s a request is parked rather than slow — this alone was the difference
between 0.73 and 5.72 sent/s end to end), and the proofread pass on.

Reasoning is switched off automatically where a model honours it; a model that
reasons anyway has its inline `<think>` output stripped at parse time.

If you can't/won't use an API key: `./convert book.epub --provider claude`
runs every batch on your logged-in `claude` CLI subscription (default model
`claude-haiku-4-5`; `MODEL` in `.env` is OpenRouter-only and never leaks into
the claude backend).

Fully local and free — two backends:

- `--provider ollama` sends batches to an [Ollama](https://ollama.com) server
  (default `http://localhost:11434/v1`, override with `OLLAMA_BASE_URL`).
  Default model `translategemma:12b` — pull it first
  (`ollama pull translategemma:12b`) or set `OLLAMA_MODEL`.
- `--provider llamacpp` sends them to a
  [llama.cpp](https://github.com/ggml-org/llama.cpp) `llama-server`
  (default `http://localhost:8080/v1`, override with `LLAMACPP_BASE_URL`), e.g.
  `llama-server -hf ggml-org/gemma-3-4b-it-GGUF -np 2 -c 8192 --jinja`.
  llama-server serves one model and ignores the requested id, so the served
  model's name is adopted automatically (set `LLAMACPP_MODEL` to pin cache
  keys); `LLAMACPP_API_KEY` matches a server started with `--api-key`.

For both, defaults adapt (unless set by flag/env): batch size 4 (small local
models silently answer only the first few items of a 16-sentence batch),
concurrency 2 (the server queues requests past its parallel slots), request
timeout 300 s. Expect a local run to be far slower than an API model unless
the model fits your GPU.

Settings precedence: **flags > shell env > `.env` > defaults**.
`./convert --help` lists everything.

## Flags

Core: `-o/--out`, `-t/--target` (comma list), `-s/--source` (default `en`),
`--provider` (`openrouter`|`gonka`|`claude`|`ollama`|`llamacpp`), `--model`, `--cache-dir` (default
`.tbook_cache`), `--limit-chapters N`, `--dry-run`, `--force` (ignore cache),
`--stats file.jsonl` (per-request latency/provider/tokens/cost log), `-v`.

`--format v2|v1` (env `FORMAT`) — the `.tbook` format version to write. Default
`v2`; `--format v1` writes the version-1 layout. See [Format version 2](#format-version-2).

`--repair` / `--no-repair` — the proofread pass (see below). **On by default for
`--provider gonka`, off everywhere else**; either flag (or `REPAIR` / `NO_REPAIR`)
overrides that.

`--context N` (env `REPAIR_CONTEXT`) — give that proofread pass the `N` preceding
sentences with their translations, so it can *fix* a wrong gender or pronoun
referent instead of being forbidden to touch it. **Use `0` (default) or `2`** —
`1` is rejected, it measures worse than no context at all. See
[Getting the best quality](#getting-the-best-quality).

`--typography` (env `TYPOGRAPHY`) — **on by default** for every provider
(`--typography=false` turns it off). At assembly, normalise the
punctuation of `ru`/`de`/`fr` translations: target-language quotation marks, dashes,
`.»`/`, »` placement, French narrow no-break spaces, and quote marks that mirror the
source sentence (a cell opens/closes a quotation iff its source does). Letters and
digits never change; alignment offsets are remapped; gate verdicts carry over to
the rewritten cells. On changed cells the pass won 1,086 : 0 decisive blind pairs
across two books, two models and three languages. Measured in
`bench-quality/reports/typography-2026-09-22.md`.

Machine integration (for scripts and services driving the converter):

- `--estimate` — parse + segment only (no API calls, no key, no python) and
  print exactly one JSON object to stdout, then exit 0:
  `{title, author, detectedLanguage, chapters, sentences, noteSentences,
  words, chars, warnings}`. `detectedLanguage` comes from the EPUB
  `dc:language` / FB2 `<lang>` metadata, normalized to a lowercase two-letter
  code (`en-US` → `en`); `null` plus a warning when the book carries none.
  Nothing else is written to stdout; parse failures exit non-zero with
  `error: …` on stderr.
- `--only-glossary` — build (or load) the book glossary, write it to
  `<out>.glossary.<src>-<tgt>.json`, open it in your system's default app for
  `.json` files, then exit — no translation runs. Edit the `tgt` of any entry
  under `terms` (or delete an entry to stop enforcing it) and re-run normally;
  the edited file is picked up verbatim instead of rebuilding the glossary, so
  the same edits apply to the real translation. Re-running `--only-glossary`
  just re-opens the file — free, no API key needed. To throw the edits away
  and go back to the model's glossary, delete the file or add `--force`. This
  is an interactive flag: it writes no `--progress-file` events, because it
  produces no `.tbook`.

  An entry may carry two optional fields the build fills in: `"kind"`
  (`person`/`place`/`org`/`thing`) and, for a named individual, `"gender"`
  (`"m"`/`"f"`). The gender reaches the prompt as a `[male]`/`[female]` tag and
  makes past-tense verbs, adjectives and pronouns agree with that character even
  where the source never states their sex — measured en→ru on text the model
  cannot recognise, agreement went from 45% to 98%
  ([report](bench-quality/reports/glossary-scale-and-gender.md)). Fix a wrong one
  by editing it, or delete the field to leave the gender unstated; a name shared
  by characters of both genders is deliberately left untagged. Tags are rendered
  only for targets that mark gender (ru, uk, pl, cs, es, fr, it, pt, ar, he, …),
  and `--no-glossary-gender` disables them everywhere.

  The `source`/`target`/`title`/`author`/`sentences` fields at the top of the
  file scope it to one book and one language pair — a file that doesn't match
  the current run (a glossary built under `--limit-chapters`, say) is reported
  and rebuilt rather than enforced on a book it was never built for. Don't
  hand-edit them.

  **One glossary per target language**: `-t de,fr` writes
  `<out>.glossary.en-de.json` and `<out>.glossary.en-fr.json`, each with its own
  cache namespace, so editing one never re-translates the other. The list is
  source→target terms, so a shared one would order the model to write in the
  wrong language — measured: an en→ru glossary enforced on six Latin targets put
  Russian into 50–73% of their sentences
  ([report](bench-quality/reports/four-model-bench-2026-08.md) §8).

  **Two entry gates run on every glossary**, whether the model built it or a
  sidecar supplied it (a loaded file used to be enforced verbatim, so nothing
  ever examined a hand-edited or carried-over entry):

  - *script* — an entry whose rendering is written in a script the target does
    not use is **dropped**, with the reason printed. That covers `JacSol →
    JacSol` for `ru` and `Irene Adler → Айрин Адлер` for `de`, which is the
    entry class that teaches the leak above.
  - *lexicon* — a one-word rendering the bilingual lexicon does not know, while
    it does know a spelling a letter or two away, is **marked**, never changed:
    the entry keeps being enforced (a dictionary does not get to overrule a
    book's own terminology) but it loses the proofread pass's "never change
    these" protection, so that pass may fix it. This is the `escritoire →
    эскртуар` class, whose 9 occurrences the protection used to preserve
    verbatim. Marked entries appear in the sidecar's own `suspect` list.
- `--progress-file file.ndjson` (env `PROGRESS_FILE`) — during a real
  conversion, append NDJSON progress events (one JSON per line, flushed per
  write, throttled to ≤ ~2 lines/sec per phase, final line of a phase always
  written): `{"ts":…,"phase":"translate|embalign|align|judge","target":"ru",
  "done":128,"total":9391}`, then `{"phase":"assemble","done":1,"total":1}`
  and finally `{"phase":"done","ok":true}` (`ok:false` + `error` on a fatal
  failure). The human progress bars are unchanged; `--dry-run`/`--estimate`
  never create the file.

Performance (defaults are measured optima — change only with reason):
`--batch-size` (16; bigger is *slower* — generation is output-bound),
`--concurrency` (32; gemini took 48 with zero 429s — lower for `:free` models),
`--align-mode` (`hybrid` default | `emb` | `llm`), `--align-batch`,
`--max-retries`, `--embalign-*` (local aligner: python/script/model/layer/
method/threshold), `--provider-sort`/`--provider-order` (OpenRouter routing;
for whole books keep the default — `throughput` sort pins one provider and
serializes concurrency).

Content: `--keep-matter`, `--skip-files pat1,pat2`, `--no-images`, `--no-notes`,
`--skip-citations` (leave bibliographic footnotes untranslated).

Quality: `--no-glossary`, `--no-glossary-gender` (drop the `[male]`/`[female]`
tags), `--only-glossary` (build/edit the glossary, see
above, then exit; `--force` rebuilds it), `--repair`/`--context N` (proofread
pass, above), `--no-lexcheck`, `--langcheck-gate=false` (leave the
wrong-language check a report instead of a gate), `--judge` (semantic verification
report, see below), `--judge-scope` (`flagged` default: suspects + a 5%
calibration sample — seconds per book | `all`), `--judge-model`,
`--judge-invalidate`, `--escalate-model` (redo flagged sentences with a
stronger model — see the warning below), `--invalidate file.json` (clear cached
translations for listed sentences, then exit).

## Format version 2

The version-2 format (`doc/specs/tbook-format-v2.md`, status Candidate since
2026-09-26) splits each chapter into a language-free skeleton and one overlay per
language, links every target token to its source words, and carries the gate
results the pipeline already has. Version 2 is the default output; pass
`--format v1` for readers that open version 1 only.

Adding a language to an existing `.tbook` (`./convert book.tbook -t en`) works
on both versions. A version-2 input is **appended to** as spec §2.4 defines:
the skeletons and every existing overlay keep their bytes and digests, only the
new `gloss/*.<lang>.json` overlays (and the footnote overlay) are added, and the
manifest is rewritten with the language, the new digests and one more
`meta.runs[]` record listing only that language. The book stays version 2, so
`--format v1` with a version-2 input is refused. A version-1 input is
rewritten whole in the requested format, as before. Only the new language is
translated; `-o` defaults to the input, updated in place.

A language the book **already has** is **replaced** (spec §2.5):
`./convert book.tbook -t ru` on a book with Russian re-translates it through
the normal pipeline and cache (use `--force` or another `--model` to get new text
rather than the cached one) and rewrites the archive. Every other entry —
`mimetype`, schema, cover, images, skeletons, every other language's overlays —
is copied byte for byte in its original order, the new `gloss/X.ru.json`
overlays take the old ones' places, and the manifest (still last) gets the new
digests and one more run record; earlier runs stay. With `--limit-chapters`
the replacement is partial: the chapters it does not cover keep their existing
overlay for that language, byte for byte with its digest unchanged.
The ZIP archive comment is not kept. An input whose `manifest.json` is not the
last entry, or is listed twice, is refused for both append and replacement,
with the entry that follows the manifest named.

```bash
# Version 2 is the default; --format v1 writes the old layout
./convert book.epub -t ru -o book.tbook
./convert book.epub -t ru --format v1 -o book-v1.tbook

# Or convert an existing version-1 file
go build -o tbook-migrate ./cmd/tbook-migrate && ./tbook-migrate v1.tbook v2.tbook
go build -o tbook-validate ./cmd/tbook-validate && ./tbook-validate v2.tbook
```

Migration is lossless for taps except where version 1 cut a word in half: on the
8-language reference sample 836,496 of 836,600 taps highlight exactly what they
did before, and all 104 differences sit in the five paragraphs the segmenter
split mid-word (the format repairs those pages instead). A single-language book
migrates at 158,421 of 158,421. Files shrink to about half: 6,963,017 to
3,554,093 bytes for the sample, 2,188,722 to 1,299,559 for a one-language book.

`--format v2` fills what a migration cannot know. Per translation it writes a
status (`raw` when no alignment shipped, `wrongLang` with the detected language
from langcheck, `rejected` or `unverified` from escalation outcomes, `skipped`
for deliberately untranslated citations) and a verdict from langcheck, lexcheck
or the judge. Each overlay lists the gates that covered *every* one of its
cells, so a missing verdict means "checked and passed" rather than "never
looked at" — a judge run over a risk-scoped sample claims `x-judge-scoped`, not
`judge`. The manifest records the input document's identity (kind, SHA-256,
identifier, title, language) so a gloss can be tied to the edition it was made
from.

## Getting the best quality

Every recommendation below is a measured result, not a preference: arms were
compared on the same book with blind pairwise judging of only the sentences that
actually differ (research log: `bench-quality/LOG.md`, and the
[speed report](https://github.com/adubovskoy/tbook_converter/issues/2)).

### The best-quality recipe

```bash
./convert book.epub -o book.tbook -s en -t ru \
    --provider gonka \        # near-free tokens — they pay for the extra pass
    --context 2               # proofread with the 2 preceding sentences visible
```

That is it. Glossary, lexcheck and hybrid alignment are already on by default,
and `--provider gonka` turns the proofread pass on by itself. On a 14.7k-sentence
novel this runs ~32 min (translate 5m + proofread 15m + align 11m) and costs a
fraction of a cent, against ~15 min on the metered default.

What each part buys, measured on the same book:

| Lever | Effect | Cost |
|---|---|---|
| Glossary (default) | recurring terms and names stay consistent book-wide | 1 call |
| Hybrid alignment (default) | 99%/97% word coverage — **better** than the LLM align pass (94%/89%) | free, local |
| Proofread pass (auto on gonka) | fixes ~4% of sentences, 87% of decisive blind judgements | 1 extra pass |
| `--context 2` on top | 4.8% of sentences instead of 3.9%, 84% precision; best alignment coverage of any arm (94.0%) | ~3x the proofread phase |
| Lexcheck (default) | offline drift report, ~87% recall at ~97% precision | free |

The proofread pass is the single biggest quality lever, and the reason to
convert on gonka at all: the defects a cheap model leaves are mostly
**grammatical** (agreement — «мы вошёл», «была высокомерие»; case government;
non-existent words like «задранила»), plus calqued idioms («Fire in the hole» →
«Огненный взрыв»). A second pass over its own output catches those; a better
translate prompt did not (see "what does not work" below).

`--context 2` targets exactly what the blind pass is forbidden to do — settle a
character's gender or a pronoun's referent. It is off by default because it
triples the proofread phase for a net +0.4% of the book; turn it on when wall
time is not the binding constraint. Two dials, not one: `--context 0` still gets
you the proofread pass.

### Free levers, whatever the provider

1. **Edit the glossary before translating.** `./convert book.epub
   --only-glossary` writes and opens `<out>.glossary.<src>-<tgt>.json`; fix how
   names, invented terms and recurring words are rendered, then run normally.
   Nothing else fixes a wrong term in every one of its 300 occurrences at once.
2. **Set the source language explicitly** (`-s`) — a wrong pivot silently
   degrades every pass.
3. **Keep the cache.** Runs resume, and a re-run with a bumped prompt contract
   re-aligns without re-translating. Never delete a cache dir to "start clean";
   use `--invalidate` for the sentences you actually distrust.
4. **Read the reports.** `<out>.lexflagged.json` costs nothing and points at
   real drift.

### On a metered provider (OpenRouter)

The defaults are the measured optimum for cost/speed and need no tuning. The one
lever worth paying for is the model: `--model google/gemini-3.7-flash` wins
**59.9% of decisive blind pairs** against the default `gemini-3.1-flash-lite`
(p=0.016, replicated on two disjoint 200-pair rounds) at the same speed and
~$1.4 instead of ~$1.1 per book — the terminology misses are what it fixes
([report](bench-quality/reports/four-model-bench-2026-08.md)). It mandates
reasoning, which the client handles by itself (one rejected request per run,
then the cheapest effort tier, 0 reasoning tokens).

If you want the quality recipe there anyway, add `--repair --context 2`: it roughly
doubles token cost (the context adds ~50% input tokens on top of a whole extra
pass) and buys less than on gonka, because gemini-class models make far fewer of
the agreement and non-word errors the pass exists to fix. Measure before paying
for it on a long book.

### Half price, hours later: OpenRouter batch models

Any OpenRouter id ending in `:batch` — `google/gemini-3.8-flash:batch`,
`google/gemini-4-carbon:batch` — is the same model at about half the per-token
price, served only by OpenRouter's asynchronous
[Batch API](https://openrouter.ai/docs/guides/features/batch-api). Pass it like
any other model (`--model`, `MODEL=`, also `--judge-model` / `--escalate-model`):

```bash
./convert book.epub --model google/gemini-3.8-flash:batch
```

What changes:

- **Each phase is one batch.** Every request of a phase is submitted together and
  the run waits for the whole batch, so `--concurrency` does not apply. OpenRouter
  promises 24 h (96 h on Google). Measured on 2026-11-16 with batches of 1–10
  requests: 4 to 81 minutes each, and size did not predict which (a whole-book
  batch has not been timed yet). A conversion
  is several batches in a row — glossary (one or two), translate, a retry wave for
  replies that did not parse, the LLM align leftovers, the judge if it is on —
  so plan for hours, not minutes.
- **Interrupting is safe.** Batch ids are journaled in `<cache-dir>/batches/`.
  After Ctrl-C, a crash or a reboot, re-run the same command: it finds its
  requests in the journal and collects the batch that is already paid for
  instead of submitting it again.
- **The cache is shared with the synchronous model.** `:batch` is not part of the
  cache key, which gives two shortcuts: build the glossary synchronously first
  (`--only-glossary --model google/gemini-3.8-flash`, seconds and cents), and
  mop up the last few sentences of a batch run by re-running with the plain id
  instead of waiting out another batch.
- **Routing.** `--provider-order` becomes the batch's provider allow-list;
  `--provider-sort` is ignored (the Batch API rejects it).
- **`--stats` cost** is the batch's charge shared out by tokens: OpenRouter
  prices the batch, not the request.
- **`--progress-file`** gains a line per batch state change while a phase waits:
  the usual `phase`/`target`/`done`/`total` plus a `batch` object (`id`,
  `status`, requests `done`/`total`, `expires_at`).

A failed or refused batch (no credits, a model without a batch variant) aborts
the run with OpenRouter's message. Batch mode is unavailable on accounts that
require Zero Data Retention: OpenRouter keeps batch data for 30 days.

### What does not work (don't spend time re-discovering)

- **`--context 1`** — rejected by the tool. One sentence back gives the model
  enough confidence to "correct" a character's gender and not enough evidence to
  get it right: 80.0% precision against 87.1% with no context at all.
- **`--align-mode llm` for a whole book** — worse coverage (94%/89% vs 99%/97%)
  and 5–8x slower than the local aligner. The hybrid gate already sends the ~4%
  of sentences that need it to the LLM.
- **A stronger `--judge-model`** — it keeps full drift recall but flags 50–70% of
  sentences on style pedantry, and rejects two thirds of its *own* escalated
  output. The same-model judge plus lexcheck is the calibrated gate.
- **`--escalate-model` with hybrid alignment** — see the escalation warning below.
- **Idiom-focused translate prompting** — an arm that added an idiom block and
  changed 49% of the book's sentences scored a statistical dead heat (50.7% vs
  49.3%, p=0.93) and aligned slightly worse.
- **`MiniMaxAI/MiniMax-M2.7` on gonka** — always reasons; ~2.4 h/book projected,
  truncated batches, sentences lost. Keep it as the fallback only, at batch 4.
- **Bigger `--batch-size`** — generation is output-bound, so bigger is *slower*,
  and on gonka a batch over 8 overflows the 16k-token output cap on verbose
  targets.
- **A second proofread pass** over the first — it changes another 1.1% of
  sentences and then dies out.

## Quality & verification

Validation proves the file is *well-formed*; three checks look at whether it is
*correct*, and only one of them stops a bad cell by itself:

- **Lexcheck** (free, offline, on by default): a bilingual dictionary scores
  every alignment pair and flags sentences on aggregate evidence — low support
  or the off-by-one *shift signature*. Measured ~87% recall on drift cascades
  at ~97% precision. Lexicons: `tools/fetch-lexicons.sh` (all pairs of
  de/en/es/fr/it/ru).
- **`--judge`**: an independent LLM reads source, translation, and word mapping,
  and writes flagged sentences to `<out>.flagged.json`. With the default
  `hybrid` alignment treat it as a **report**, not an automatic gate — the
  judge over-flags the embedding aligner's per-word style (measured 53–57%
  false flags on correct de→ru alignments — see the speed report, issue #2).

- **Language check** (free, offline, always on, and a **gate** since it is the
  only thing that sees this defect): flags translations that are not in the
  target language at all — words in a script neither language uses (a batch
  answered in Chinese; a Russian glossary enforced on a German target), the
  source copied through untranslated, and one answer served for two targets
  (`ru`/`uk`, `es`/`pt` — same script, so nothing else sees it). Validation
  checks structure, the alignment `q` scores how well the words line up with
  whatever text arrived, and lexcheck needs dictionary lookups, so text it
  cannot look up produces no evidence at all — 16 fluent Chinese sentences once
  shipped at `q = 1.000` in a file that validated.

  It works at two levels:

  1. **Per batch, during translation.** After a translate or proofread reply
     parses, every returned sentence is checked against the target's script. One
     wrong-language sentence fails the whole batch: it is re-sent with one added
     line naming the target language (which also changes the request body, so
     the gateway cannot answer it from cache). When the retry budget is spent
     the offending sentences are **not written to the cache** — the run leaves
     them untranslated rather than freezing another language into the book.
  2. **Over the finished text, before anything else consumes it** — before
     lexcheck, the align gate and the judge scope. Flagged cells are
     re-translated with the glossary entries whose renderings are in a foreign
     script held back from the prompt, twice; what still fails ships
     untranslated in version 1 and keeps its text with `s: "wrongLang"` in
     version 2 (spec §6.7), with the count printed. `--langcheck-gate=false`
     restores the old report-only behaviour.

  Order matters: on a contaminated book lexcheck's flag list *is* the
  contamination — 1 011 of 1 017 German flags in one book were wrong-language
  cells, every one reported as `low-support`, i.e. as suspected positional
  drift, whose remedy cannot fix a sentence that is in the wrong language.

  The reports are written either way: `<out>.langflagged.json` (per language,
  ready for `--invalidate`) with the per-sentence evidence beside it in
  `<out>.langflagged.detail.json`.

To redo sentences a report (or your own reading) flagged:

```bash
./convert book.epub --invalidate book.tbook.langflagged.json   # or .lexflagged.json
./convert book.epub -o book.tbook        # re-translates only those
```

`--invalidate` clears the cached translation, the proofread text and the
alignment in the namespaces **this** command reads, so pass it the same
`--model`, glossary and `--repair`/`--context` settings the book was made with
(a `{language: [sentences]}` file, which the language check writes, clears only
the languages it names).

**Escalation warning** (measured — speed report, issue #2): with the default
`hybrid` alignment, leave `--escalate-model` off. The hybrid gate already
LLM-re-aligns every suspicious sentence inside the pipeline; the post-run
lexcheck flags that remain are almost entirely dictionary-coverage artifacts
(foreign quotes, macaronic passages) with correct alignments. Escalating them
burns tokens for little gain — and never use a reasoning-tier model (`*-pro`)
as the escalator (p95 90 s/request).

**What escalation ships.** Flagged sentences are re-translated and re-aligned
by `--escalate-model`, re-checked by the same gates (lexcheck + judge), and
anything still flagged gets one more attempt. Escalated text the LLM aligner
leaves unaligned is aligned by the local embedding aligner (started on demand
if the run had none). Escalation never costs a cell its translation or its
highlights: when it fails — a request error, an empty or wrong-language reply,
text that cannot be aligned, or output still flagged after the second attempt —
the cell keeps its original translation and alignment, is listed in
`<out>.unverified.json`, and in version 2 ships as `unverified` with the
original's failing verdict. Only a cell that had no original translation keeps
the escalated text as it is.

**Learner-visible metrics** (free, offline, no API): `cmd/tapledger` classifies
every (source word, language) tap of a finished `.tbook` into the six classes a
reader actually gets — `clean` / `clean-multi` / `shared` / `smear` / `none` /
`dead-sentence` — and reports the content-word silent share; `cmd/consensus`
takes a book with ≥ 3 targets and reports, per source-word slot, which languages
highlight it, giving unanimous %, solo misses per language (the per-language
aligner regression signal) and unanimous misses. Both read format version 1 and
2, score a version-2 file through the version-2 tap algorithm, and take
`--content-only` and `--json`. Neither sees a fluent mistranslation — they score
the mapping, not the meaning. Usage, per-class definitions and the reference
numbers they are held to: `bench-quality/README.md`.

## How it works (short version)

Translation and alignment are **two decoupled passes** — a single combined
pass collapses into positional drift at batch scale. Pass 1 translates
(`{id,src}` → text). Pass 2 aligns the finished translation: locally via
SimAlign-style LaBSE embeddings (mutual argmax plus silent-word recall for the
content words argmax leaves dark, `EMBALIGN_METHOD=itermax-silent-cc` —
structurally immune to positional drift, and it *beats* the LLM align pass on
lexcheck for en→ru and de→ru), with the LLM numbered-echo contract (`"index:text"`) as fallback for
gated sentences. The raw pass-1 text is canonical: alignment can place
highlights but can never rewrite the text. Everything is cached per sentence
(`promptVersion|model|source|target|src`), so runs resume and contract bumps
re-align without re-translating.

Between the two, an optional **pass 1.5 proofreads** the translation
(`{id,src,tr}` → fixed text) so pass 2 aligns the text that actually ships. It
fixes what a learner would copy — agreement, verb/preposition government,
non-words, calqued idioms, register — and is forbidden to paraphrase, to guess a
character's gender or referent without context, or to touch the enforced
glossary. Measured on gonka/Kimi-K2.6: it rewrites ~4% of a book's sentences and
wins 87% of the decisive blind pairwise judgements on exactly those sentences
(p=3.4e-05), for ~5 extra minutes and no change in alignment coverage. That is
why it is default-on where tokens are free and off where they are metered.
With `--context N` each item also carries the `N` preceding sentences and their
translations (`prev`), which flips the "never guess a gender or referent" rule
into "settle it from `prev` where `prev` settles it".
Proofread text lives in its own cache namespace and the final aligned entry
carries a `+rp` marker (`+rp:c2` with context), so toggling the pass — or the
context — never re-translates a book and never serves an alignment built from
another variant.

Idioms and phrasal verbs map as units: "piss off" → "отвали" claims both
source words (tapping either highlights the pair). The LLM align prompt has an
explicit fixed-expression rule, and the local aligner glues uncovered
expression words to a neighbor's target when embeddings support it
(`EMBALIGN_GLUE_MIN`, default 0.3; 0 disables) — measured +17pp source-word
tap coverage on a real novel with no drift-detection regression.

Full details: [the speed report](https://github.com/adubovskoy/tbook_converter/issues/2) (measurements & tuning),
[`../doc/specs/tbook-format.md`](../doc/specs/tbook-format.md) (format),
[`../doc/specs/article.md`](../doc/specs/article.md) (design history).

## Provenance stamped into the file

Every assembled `.tbook` carries a run record in `manifest.meta`
([spec §3.4](../doc/specs/tbook-format.md#34-meta--provenance-and-service-metadata)):
converter version and commit, the provider, the model of each pass
(translate / align / repair / judge / escalate / embed), each pass's prompt-contract
version, and the run's settings — so months later you can tell what produced a
book. Reading a `.tbook` back (adding a language) appends a record instead of
replacing the history; a version-1 re-run with unchanged settings only moves
`updatedAt`, while a version-2 append or replacement always adds its record
(spec §3.10; at most 20 are kept).

No credentials, hosts, or paths go in there — the spec forbids it and a `.tbook`
gets shared. Inspect it with:

```bash
unzip -p book.tbook manifest.json | jq .meta
```

The version comes from `internal/buildinfo`, `"dev"` unless stamped at build time:

```bash
go build -ldflags "-X github.com/dimando/reader/converter/internal/buildinfo.Version=1.5.1" \
  -o convert ./cmd/convert
```

The commit needs no flag — Go embeds the VCS revision automatically.

## Ship it

```bash
cp book.tbook ../android/app/src/main/assets/sample.tbook
```

The app also imports any `.tbook` at runtime via its file picker.

## Desktop app (GUI)

`cmd/convert-gui` is a [Wails v3](https://v3.wails.io) desktop app around the same pipeline:
setup wizard for provider API keys (with test-connection and how-to-get-a-key guides), drag-in a
book → estimate → convert with live progress and cost, a queue with history, and interrupt-safe
resume from the shared cache. Settings and job history live in
`~/.config/tbook-converter/`, cache and run logs in `~/.cache/tbook-converter/`.

```bash
go install github.com/wailsapp/wails/v3/cmd/wails3@v3.0.0-beta.15   # once; Linux also needs
                                                                    # GTK4 + WebKitGTK 6.0 dev headers
make gui-dev        # hot-reload development shell
make gui-build      # production binary → cmd/convert-gui/bin/tbook-converter
make gui-package    # platform packages (AppImage/deb/rpm, .app, NSIS)
```

The GUI binary embeds the full CLI — `tbook-converter convert <args>` behaves exactly like
`convert <args>` — and re-execs itself that way for every conversion, so one file ships both.
The GUI never reads `.env`: it passes credentials and absolute paths per run.

## Code layout

```
cmd/convert        CLI entrypoint (flags, orchestration, --dry-run)
cmd/convert-gui    Wails v3 desktop app (Svelte 5 frontend, self-execs the CLI)
cmd/driftdemo      microscope: pipeline + lexcheck + judge on a small passage
cmd/lexeval        lexcheck benchmark (synthetic drift injection on a .tbook)
internal/buildinfo producer identity (version, VCS commit) for manifest.meta
internal/cli       the convert command's implementation (cmd/convert is a thin wrapper)
internal/gui       GUI backend: job queue, subprocess runner, key checks, pricing, settings
internal/config    .env + flag resolution
internal/embalign  local embedding word aligner (tools/embalign.py subprocess)
internal/epub      EPUB → chapters of paragraph text
internal/fb2       FB2/FB2.zip → the same parsed-book structure
internal/segment   sentence segmentation + word tokenization (rune offsets)
internal/align     model chunks → highlight spans located in the raw translation
internal/cache     resumable on-disk translation cache (sha256-keyed)
internal/translate LLM clients (OpenRouter HTTP, claude CLI), prompts, batching/retry
internal/tbook     data model, ZIP assembly, validation (format version 1)
internal/tbook/v2  format version 2: types, tokenizer, ids, digests, writer, validator
internal/tbook/v2/migrate  version 1 -> version 2 conversion (spec Annex A), the reverse
                   (v2 -> v1-shaped model, ReadBook for either version) and the
                   overlays of an appended language (spec §2.4)
cmd/tbook-migrate  convert an existing .tbook from version 1 to version 2
cmd/tbook-validate check a version-2 .tbook against the spec
```
