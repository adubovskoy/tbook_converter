// Package cli is the convert command's implementation: EPUB/FB2 → .tbook,
// translating every sentence with word-level alignment. cmd/convert is a thin
// wrapper around it; the GUI binary re-execs itself through it in CLI mode.
// Run is single-shot per process (package-level sinks) — never call it twice.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dimando/reader/converter/internal/cache"
	"github.com/dimando/reader/converter/internal/config"
	"github.com/dimando/reader/converter/internal/embalign"
	"github.com/dimando/reader/converter/internal/epub"
	"github.com/dimando/reader/converter/internal/fb2"
	"github.com/dimando/reader/converter/internal/langcheck"
	"github.com/dimando/reader/converter/internal/lexcheck"
	"github.com/dimando/reader/converter/internal/progress"
	"github.com/dimando/reader/converter/internal/segment"
	"github.com/dimando/reader/converter/internal/tbook"
	v2 "github.com/dimando/reader/converter/internal/tbook/v2"
	"github.com/dimando/reader/converter/internal/translate"
	"github.com/dimando/reader/converter/internal/typography"
)

// statsLog is the shared per-request JSONL sink (--stats); nil = disabled.
// Package-level so every pass's client (translate, judge, escalate) shares it.
var statsLog *translate.Stats

// progressLog is the NDJSON progress-event sink (--progress-file); nil =
// disabled (every call site is nil-safe). Package-level for the same reason
// as statsLog: the pipeline, judge, and assembly all report into it.
var progressLog *progress.Sink

// Main wraps Run with the CLI's exact exit contract: 0 on success and on
// --help (usage already printed by the FlagSet), otherwise `error: <err>` on
// stderr and 1.
func Main(args []string) int {
	if err := Run(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0 // usage already printed
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}

// Run executes the converter CLI with args = os.Args[1:].
func Run(args []string) error {
	runStart := time.Now()
	cfg, err := config.Load(args)
	if err != nil {
		return err
	}
	// --estimate: parse + segment only, print ONE JSON object to stdout, exit.
	// Handled before any other setup so nothing else can reach stdout.
	if cfg.Estimate {
		return runEstimate(cfg)
	}
	if cfg.StatsPath != "" {
		statsLog, err = translate.OpenStats(cfg.StatsPath)
		if err != nil {
			return fmt.Errorf("open --stats file: %w", err)
		}
		defer statsLog.Close()
		fmt.Printf("Per-request metrics → %s\n", cfg.StatsPath)
	}

	// Machine-readable NDJSON progress events for a supervising process
	// (--progress-file / PROGRESS_FILE); real conversions only — a --dry-run
	// or --only-glossary produces no .tbook, so it must not create the file
	// (and must not report a "done" event a supervisor would read as success).
	if cfg.ProgressFile != "" && !cfg.DryRun && !cfg.OnlyGlossary {
		progressLog, err = progress.Open(cfg.ProgressFile)
		if err != nil {
			return fmt.Errorf("open --progress-file: %w", err)
		}
		defer progressLog.Close()
	}
	err = convert(cfg, runStart)
	progressLog.Done(err) // best-effort terminal event; nil-safe when disabled
	return err
}

// convert is the full conversion path — everything after flag and sink setup.
func convert(cfg *config.Config, runStart time.Time) error {
	var err error
	// Load the source book (no API). Two inputs are accepted:
	//   • an .epub  — parsed + segmented (the fresh-conversion path);
	//   • a .tbook — read back so a new target language can be added without the
	//     source EPUB. Existing translations are preserved verbatim; only the
	//     new target(s) in --target are translated and merged in.
	var (
		title, author string
		cover         []byte
		images        map[string][]byte
		notes         map[string]*tbook.Note
		meta          *tbook.Meta // provenance (§3.4): carried over from a .tbook input
		outChapters   []tbook.Chapter
		sentences     []*tbook.Sentence // chapter prose + figure captions + table cells
		noteSents     []*tbook.Sentence
		citeSents     []*tbook.Sentence
		writeTargets  []string    // final manifest targetLangs
		srcID         *v2.Source  // --format v2: which document this came from (§3.6)
		appendTo      *v2.Archive // a version-2 input: the new languages are appended (§2.4)
	)

	if strings.HasSuffix(cfg.Input, ".tbook") {
		fmt.Printf("Reading %s ...\n", cfg.Input)
		rb, arc, err := readTbookInput(cfg)
		if err != nil {
			return err
		}
		appendTo = arc
		cfg.Source = rb.Source // the archive is authoritative for the source language
		title, author = rb.Title, rb.Author
		cover, images, notes, meta = rb.Cover, rb.Images, rb.Notes, rb.Meta
		if cfg.LimitChapters > 0 && cfg.LimitChapters < len(rb.Chapters) {
			rb.Chapters = rb.Chapters[:cfg.LimitChapters]
		}
		outChapters = rb.Chapters
		sentences, noteSents, citeSents = rb.Sentences()
		writeTargets = mergeTargets(rb.Targets, cfg.Targets)
		fmt.Printf("  %q by %s — %d chapters, %d images, %d notes; have %v, adding %v\n",
			title, author, len(outChapters), len(images), len(notes), rb.Targets, cfg.Targets)
	} else {
		fmt.Printf("Parsing %s ...\n", cfg.Input)
		var book *epub.Book
		if lower := strings.ToLower(cfg.Input); strings.HasSuffix(lower, ".fb2") ||
			strings.HasSuffix(lower, ".fb2.zip") {
			book, err = fb2.Parse(cfg.Input)
			if err != nil {
				return fmt.Errorf("parse fb2: %w", err)
			}
		} else {
			book, err = epub.ParseOpts(cfg.Input, epub.Options{
				SkipMatter: !cfg.KeepMatter,
				SkipExtra:  cfg.SkipFiles,
				NoImages:   cfg.NoImages,
				NoNotes:    cfg.NoNotes,
			})
			if err != nil {
				return fmt.Errorf("parse epub: %w", err)
			}
		}
		chapters := book.Chapters
		if cfg.LimitChapters > 0 && cfg.LimitChapters < len(chapters) {
			chapters = chapters[:cfg.LimitChapters]
		}
		coverState := "no"
		if book.Cover != nil {
			coverState = "yes"
		}
		fmt.Printf("  %q by %s — %d chapters, cover: %s, %d images, %d notes\n",
			book.Title, book.Author, len(chapters), coverState, len(book.Images), len(book.Notes))
		for _, w := range book.Warnings {
			fmt.Fprintf(os.Stderr, "  warning: %s\n", w)
		}

		outChapters, sentences = segment.BuildSentenceObjects(chapters, cfg.Source)
		notes, noteSents, citeSents = segment.BuildNotes(book.Notes, cfg.Source)
		title, author, cover, images = book.Title, book.Author, book.Cover, book.Images
		writeTargets = cfg.Targets
		if cfg.Format == config.FormatV2 {
			srcID = sourceIdentity(cfg.Input, book)
		}
	}

	// Everything below translates `translatable`; citations join it unless
	// skipped (untranslated citations are legal — empty tr).
	translatable := append(append([]*tbook.Sentence{}, sentences...), noteSents...)
	if !cfg.SkipCitations {
		translatable = append(translatable, citeSents...)
	}
	allSents := append(append([]*tbook.Sentence{}, sentences...), noteSents...)
	allSents = append(allSents, citeSents...)

	words := 0
	for _, s := range sentences {
		words += len(s.Words)
	}
	fmt.Printf("  %d sentences (~%d words) + %d note sentences (%d in citations%s)\n",
		len(sentences), words, len(noteSents)+len(citeSents), len(citeSents),
		map[bool]string{true: ", skipped", false: ""}[cfg.SkipCitations])

	if cfg.DryRun {
		printDryRun(sentences, outChapters, notes)
		return nil
	}

	// Must precede any cache math: cache keys embed the model id.
	if err := ensureLlamaCppModel(cfg); err != nil {
		return err
	}

	// One lexicon loader for the whole run: the glossary gates and miner and
	// the hybrid align gate want the same per-target dictionaries.
	lexDicts := lexDictLoader(cfg)

	// The glossary is a user-editable JSON file alongside the output .tbook
	// (--only-glossary writes and opens it for editing before any translation
	// runs). Once it exists, every later run loads it verbatim — edits
	// included — instead of rebuilding it from the model. The file is scoped
	// to this book and language pair; one built for another is ignored.
	//
	// EVERY target gets its own: a glossary is a list of source→TARGET terms,
	// so one target's list enforced on another asks the model to write in the
	// wrong language (measured: an en→ru glossary enforced on six Latin targets
	// put Russian into 50–73% of their sentences — bench-quality/reports/
	// four-model-bench-2026-08.md §8).
	wantGlossary := cfg.Glossary || cfg.OnlyGlossary
	glossaries := resolveGlossaries(cfg, title, author, len(sentences), lexDicts)
	needsGlossaryBuild := false
	for _, g := range glossaries {
		needsGlossaryBuild = needsGlossaryBuild || g.needsBuild
	}

	// Verify/QA loop: clear the cached translation, proofread text and
	// alignment of the flagged sentences, then exit — in the namespaces THIS
	// configuration reads, per target, so a re-run redoes exactly them.
	if cfg.Invalidate != "" {
		return runInvalidate(cfg, glossaries, translatable)
	}

	// Only the unfinished work needs the LLM; a fully-cached run assembles
	// offline (resume / re-assemble) without a key or CLI.
	countPending := func() int {
		n := 0
		for _, g := range glossaries {
			n += pendingFinal(cfg, translatable, []string{g.target}, g.cacheModel)
		}
		return n
	}
	needAPI := countPending() > 0 || needsGlossaryBuild || cfg.Judge
	switch {
	case cfg.OnlyGlossary:
		// The run stops after the glossary pass: only building one needs the LLM.
		needAPI = needsGlossaryBuild
	case cfg.AlignMode == config.AlignEmb && !needsGlossaryBuild && !cfg.Judge:
		// emb aligns locally: only the text passes need the LLM.
		needAPI = false
		for _, g := range glossaries {
			needAPI = needAPI || pendingText(cfg, translatable, []string{g.target}, g.cacheModel) > 0
		}
	}
	var client *translate.Client
	if needAPI {
		switch cfg.Provider {
		case config.ProviderClaude:
			if _, err := exec.LookPath(cfg.ClaudeBin); err != nil {
				return fmt.Errorf("--provider claude needs the Claude Code CLI (%q not found in PATH); "+
					"install it or set CLAUDE_BIN", cfg.ClaudeBin)
			}
		case config.ProviderOllama:
			models := []string{cfg.Model}
			if cfg.Judge && cfg.JudgeModel != cfg.Model {
				models = append(models, cfg.JudgeModel)
			}
			if cfg.EscalateModel != "" && cfg.EscalateModel != cfg.Model {
				models = append(models, cfg.EscalateModel)
			}
			for _, m := range models {
				if err := translate.CheckOllama(cfg.BaseURL, m); err != nil {
					return err
				}
			}
		case config.ProviderLlamaCpp:
			served, err := translate.ServedModels(cfg.BaseURL, cfg.APIKey)
			if err != nil {
				return fmt.Errorf("can't reach the llama.cpp server at %s (%v) — is llama-server running?",
					cfg.BaseURL, err)
			}
			// llama-server ignores the requested id, so a mismatch cannot fail
			// a call — it would only mislabel the cache; say so and continue.
			if !translate.ServedBy(served, cfg.Model) {
				fmt.Printf("note: the llama.cpp server serves %s, not %q — requests use the served model; cache keys keep %q\n",
					strings.Join(served, ", "), cfg.Model, cfg.Model)
			}
		case config.ProviderGonka:
			if cfg.APIKey == "" && countPending() > 0 {
				return fmt.Errorf("%d sentences need translating but GONKA_API_KEY is not set "+
					"(get a key at https://proxy.gonka.gg and put it in converter/.env)", countPending())
			}
		default:
			if cfg.APIKey == "" && countPending() > 0 {
				return fmt.Errorf("%d sentences need translating but OPENROUTER_API_KEY is not set "+
					"(put it in converter/.env — see .env.example — use --provider claude "+
					"to run on your Claude subscription, or --provider ollama for a local model)", countPending())
			}
		}
		client = translate.NewClient(clientOptions(cfg, cfg.Model, cfg.Temperature))
		if err := checkPassKeys(cfg); err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Glossary pass: build the book glossary unless the sidecar already
	// supplied one (loaded above, along with its cache namespace) — the hash
	// namespaces the cache so translations made under a different glossary
	// never mix.
	if wantGlossary {
		for _, g := range glossaries {
			if g.needsBuild {
				// A missing lexicon only costs the coined-term class of
				// candidates (names are mined without it), so a nil dict is
				// fine — lexDictLoader already reports it.
				entries, ghash, berr := translate.BuildGlossary(ctx, client, sentences,
					translate.GlossaryBuild{
						CacheDir: cfg.CacheDir,
						Source:   cfg.Source, Target: g.target,
						Title: title, Author: author,
						Lexicon: glossLexicon(lexDicts(g.target)),
						Gender:  cfg.GlossaryGender,
					})
				if berr != nil {
					return fmt.Errorf("glossary %s→%s: %w", cfg.Source, g.target, berr)
				}
				g.entries, g.cacheModel = entries, translate.CacheKeyModel(nsModel(cfg), ghash)
				gateGlossary(cfg, g, lexDicts)
				if werr := translate.WriteGlossaryFile(g.path, g.scope, g.entries); werr != nil {
					fmt.Printf("Glossary: couldn't write %s (%v) — edits won't be picked up next run\n", g.path, werr)
				}
			} else {
				fmt.Printf("Glossary [%s]: using %d term(s) from %s\n", g.target, len(g.entries), g.path)
			}
			fmt.Printf("Glossary [%s]: %d enforced terms (cache namespace %s)\n",
				g.target, len(g.entries), g.cacheModel)
		}

		if cfg.OnlyGlossary {
			fmt.Println("Edit the file(s) below to change how terms are translated, then re-run " +
				"without --only-glossary to translate.")
			fmt.Println("(delete one, or re-run with --only-glossary --force, to rebuild it from the model)")
			for _, g := range glossaries {
				fmt.Printf("  %s\n", g.path)
			}
			// Opening one editor per language would bury the user under windows;
			// a single target still opens, which is the common case.
			if len(glossaries) == 1 {
				if oerr := openGlossary(glossaries[0].path); oerr != nil {
					fmt.Printf("(couldn't open it automatically: %v — open it yourself)\n", oerr)
				}
			}
			return nil
		}
	}

	// Held past the translate block so the language gate can re-translate with
	// the same client, aligner and settings instead of a second configuration.
	var pipe *translate.Pipeline
	if pending := countPending(); pending > 0 {
		via := cfg.Model
		switch cfg.Provider {
		case config.ProviderGonka:
			via = cfg.Model + " (gonka at " + cfg.BaseURL + ")"
		case config.ProviderClaude:
			via = "claude CLI (subscription) / " + cfg.Model
		case config.ProviderOllama:
			via = cfg.Model + " (ollama at " + cfg.BaseURL + ")"
		case config.ProviderLlamaCpp:
			via = cfg.Model + " (llama.cpp at " + cfg.BaseURL + ")"
		}
		if client.Batched() {
			via += " (OpenRouter Batch API)"
			fmt.Println("Batch mode: each phase is submitted as one batch and waits for it — minutes to hours,\n" +
				"  up to 96 h on Google. Ctrl-C is safe: the batch keeps running, re-run the same command to collect it.")
		}
		fmt.Printf("%s %s→%s via %s ...\n", pendingPhaseVerb(cfg, translatable, glossaries),
			cfg.Source, strings.Join(cfg.Targets, ","), via)
		if cfg.Repair {
			fmt.Println("Proofread pass ON (one extra LLM pass over every translation before aligning).")
			if cfg.RepairContext > 0 {
				fmt.Printf("  with --context %d: each item carries the %d preceding sentences "+
					"(better fixes, ~3x this phase's time).\n", cfg.RepairContext, cfg.RepairContext)
			}
		}
		pipe = &translate.Pipeline{
			Client: client, CacheDir: cfg.CacheDir, Source: cfg.Source,
			BatchSize: cfg.BatchSize, AlignBatch: cfg.AlignBatch,
			Concurrency: cfg.Concurrency,
			Force:       cfg.Force,
			Repair:      cfg.Repair, RepairContext: cfg.RepairContext,
			AlignMode: cfg.AlignMode, EmbQMin: cfg.EmbQMin,
			Progress:    progressLog,
			Expressions: cfg.Expressions, NoMirror: cfg.NoMirror,
		}
		if cfg.Expressions {
			fmt.Println("EXPERIMENTAL expression pass ON (idiom/phrasal-verb tags feed the translate prompt).")
		}
		if cfg.NoMirror {
			fmt.Println("EXPERIMENTAL translate prompt without the mirror-the-source clause.")
		}
		if cfg.AlignMode != config.AlignLLM {
			fmt.Printf("Starting embedding aligner (%s, %s) ...\n", cfg.EmbModel, cfg.EmbMethod)
			aligner, err := embalign.Start(embalign.Options{
				Python: cfg.EmbPython, Script: cfg.EmbScript,
				Model: cfg.EmbModel, Layer: cfg.EmbLayer, Method: cfg.EmbMethod,
				SrcLang: cfg.Source,
			})
			switch {
			case err == nil:
				defer aligner.Close()
				pipe.EmbAligner = aligner
				pipe.LexDicts = lexDicts
				// EXPERIMENTAL (research-only): expression spans for the
				// aligner's unit-glue step. Off unless --units-file is given.
				if cfg.UnitsFile != "" {
					units, uerr := embalign.LoadUnitsFile(cfg.UnitsFile)
					if uerr != nil {
						return uerr
					}
					pipe.Units = units
					fmt.Printf("EXPERIMENTAL unit spans from %s (aligner glue: EMBALIGN_UNIT_GLUE=%q)\n",
						cfg.UnitsFile, os.Getenv("EMBALIGN_UNIT_GLUE"))
				}
			case cfg.AlignModeExplicit:
				return err
			default:
				// The hybrid default must not break a machine without the local
				// aligner: degrade to the LLM align pass and say how to get the
				// free one back.
				fmt.Printf("Embedding aligner unavailable (%v)\n"+
					"  — falling back to --align-mode llm for this run.\n", err)
				cfg.AlignMode = config.AlignLLM
				pipe.AlignMode = config.AlignLLM
			}
		}
		t0 := time.Now()
		// One run per target: the enforced glossary and the cache namespace it
		// implies are per language, and the pipeline holds one of each.
		for _, g := range glossaries {
			pipe.Glossary, pipe.CacheModel = g.entries, g.cacheModel
			if err := pipe.Run(ctx, translatable, []string{g.target}); err != nil {
				return err
			}
		}
		fmt.Printf("Pipeline (translate+align) wall time: %s\n", time.Since(t0).Round(time.Second))
	} else {
		fmt.Println("All sentences already cached — assembling offline (no API calls).")
	}

	// Fill from cache + assemble. Citation sentences are filled too (they may
	// be cached from earlier runs); missing ones stay empty.
	found, missing := 0, 0
	for _, g := range glossaries {
		f, m := translate.FillFromCache(allSents, []string{g.target}, cfg.CacheDir, cfg.Source,
			finalModel(cfg, g.cacheModel), g.cacheModel, repairModel(cfg, g.cacheModel))
		found, missing = found+f, missing+m
	}
	fmt.Printf("Filled %d translations from cache (%d missing).\n", found, missing)

	// Verification passes. Lexcheck is the free, offline gate: a bilingual
	// dictionary statically catches positional-drift signatures. The judge
	// (spec §10.4) is the semantic gate: an independent LLM catches wrong-word
	// mappings and mistranslations the dictionary cannot see. With
	// --escalate-model, everything flagged is immediately redone by the
	// stronger model — in the primary cache namespace, so the book stays one
	// cheap-model file with only the hard few percent escalated.
	// The language gate runs FIRST, before lexcheck, the judge scope and the
	// align gate consume anything: on a contaminated book lexcheck's flag list
	// IS the contamination (1011 of 1017 German flags in 19.tbook are
	// wrong-language cells), and it reports every one of them as low-support —
	// suspected positional drift, whose remedy cannot fix a sentence that is in
	// the wrong language. Everything downstream spends its budget on a defect it
	// cannot see, let alone repair, unless this runs first.
	if err := runLangGate(ctx, cfg, glossaries, translatable, pipe); err != nil {
		return err
	}
	flaggedSet := map[string]bool{}
	if cfg.Lexcheck {
		for _, src := range runLexcheck(cfg, translatable) {
			flaggedSet[src] = true
		}
	}
	// Wrong-language output is invisible to every other gate, so the report
	// always runs: it is a pure string check over the text already in memory.
	runLangcheck(cfg, translatable)
	if cfg.Judge {
		judgeInput := translatable
		var sample []string
		if cfg.JudgeScope == config.JudgeScopeFlagged {
			judgeInput, sample = judgeScopeFlagged(cfg, translatable, flaggedSet)
		}
		t0 := time.Now()
		flagged, err := runJudge(ctx, cfg, glossaries, judgeInput)
		if err != nil {
			return err
		}
		fmt.Printf("Judge wall time: %s\n", time.Since(t0).Round(time.Second))
		for _, src := range flagged {
			flaggedSet[src] = true
		}
		reportCalibration(sample, flagged)
	}
	esc := newEscalationOutcome()
	if cfg.EscalateModel != "" && len(flaggedSet) > 0 {
		flagged := make([]string, 0, len(flaggedSet))
		for src := range flaggedSet {
			flagged = append(flagged, src)
		}
		sort.Strings(flagged)
		t0 := time.Now()
		emb := &lazyAligner{cfg: cfg, pipe: pipe}
		err := escalate(ctx, cfg, glossaries, translatable, flagged, esc, emb.get)
		emb.close()
		if err != nil {
			return err
		}
		fmt.Printf("Escalation wall time: %s\n", time.Since(t0).Round(time.Second))
	}

	gates := finalizeCells(cfg, allSents, writeTargets, skippedCitations(cfg, citeSents), esc,
		outChapters, notes, appendTo != nil || cfg.Format == config.FormatV2)

	fmt.Printf("Writing %s ...\n", cfg.Out)
	progressLog.Update("assemble", "", 0, 1)
	// Stamp this run into the file's provenance (§3.4). Appended, not replaced:
	// a .tbook read back above keeps every earlier run — and any bookkeeping
	// another tool left in meta — while a re-assembly with unchanged settings
	// collapses into the previous record instead of piling up.
	if meta == nil {
		meta = &tbook.Meta{}
	}
	glossTerms := 0
	for _, g := range glossaries {
		glossTerms += len(g.entries)
	}
	run := metaRun(cfg, cfg.Targets, glossTerms, runStart)
	out := &tbook.Book{
		Title: title, Author: author,
		Source: cfg.Source, Targets: writeTargets,
		Cover: cover, Images: images, Notes: notes,
		Meta:     meta,
		Chapters: outChapters,
	}
	if appendTo != nil {
		run.Options["tokenizer"] = v2.TokenizerID
		if err := appendV2(cfg, out, appendTo, run, gates); err != nil {
			return err
		}
		progressLog.Update("assemble", "", 1, 1)
		fmt.Printf("Total wall time: %s\n", time.Since(runStart).Round(time.Second))
		return nil
	}
	if cfg.Format == config.FormatV2 {
		// The tokenizer the links are written against; §3.10 asks for it and
		// §11.2 makes it the aligner's contract with every consumer.
		run.Options["tokenizer"] = v2.TokenizerID
		// migrate appends the run record itself, so meta is left alone here.
		if err := writeV2(cfg, out, srcID, run, gates); err != nil {
			return err
		}
		progressLog.Update("assemble", "", 1, 1)
		fmt.Printf("Total wall time: %s\n", time.Since(runStart).Round(time.Second))
		return nil
	}
	meta.AppendRun(run)
	if err := tbook.Write(cfg.Out, out); err != nil {
		return fmt.Errorf("assemble: %w", err)
	}
	progressLog.Update("assemble", "", 1, 1)
	if fi, err := os.Stat(cfg.Out); err == nil {
		fmt.Printf("Done. %s (%d KB)\n", cfg.Out, fi.Size()/1024)
	}

	// Validate against the full manifest target set (existing + newly added).
	rep := tbook.Validate(out, writeTargets)
	fmt.Printf("Validation: %d sentences, %d empty, %d offset_errors, %d struct_errors — %s\n",
		rep.Sentences, rep.Empty, rep.OffsetErrors, rep.StructErrors, status(rep))
	unaligned := ""
	if rep.Unaligned > 0 {
		unaligned = fmt.Sprintf(" (%d sentences carry no alignment — raw fallback / skipped citations)", rep.Unaligned)
	}
	fmt.Printf("Coverage: %.0f%% of target words aligned, %.0f%% of source words highlighted%s\n",
		100*rep.TgtCoverage(), 100*rep.SrcCoverage(), unaligned)
	if rep.TgtCoverage() < tbook.CoverageWarn && rep.Empty == 0 {
		fmt.Printf("  WARNING: low alignment coverage (%.0f%% < %.0f%%) — alignment may be "+
			"positionally drifted or mostly empty. Note: coverage cannot detect a "+
			"partial drift or wrong-word mapping; run --judge to verify semantically.\n",
			100*rep.TgtCoverage(), 100*tbook.CoverageWarn)
	}
	if rep.OffsetErrors > 0 || rep.StructErrors > 0 {
		return fmt.Errorf("validation failed: %d offset errors, %d struct errors",
			rep.OffsetErrors, rep.StructErrors)
	}
	fmt.Printf("Total wall time: %s\n", time.Since(runStart).Round(time.Second))
	return nil
}

// finalizeCells resolves the v2 gate state (when wantGates) and only then runs
// the typography pass. Gate outcomes are keyed by source sentence but derived
// from the translation text — the verdict cache keys on the exact text and
// alignment — so they must be read against the text the gates saw; annotate
// later stamps them on the post-typography cell. The v1 file carries no gate
// state, so there the order does not matter.
func finalizeCells(cfg *config.Config, sents []*tbook.Sentence, targets []string,
	citations map[*tbook.Sentence]bool, esc *escalationOutcome,
	chapters []tbook.Chapter, notes map[string]*tbook.Note, wantGates bool) *gateState {

	var g *gateState
	if wantGates {
		g = newGateState(cfg, sents, targets, citations, esc)
	}
	if cfg.Typography {
		applyTypography(cfg.Targets, chapters, notes)
	}
	return g
}

// applyTypography runs the punctuation pass over this run's targets, body and
// notes, after every gate so judges and aligners saw the raw model text.
func applyTypography(targets []string, chapters []tbook.Chapter, notes map[string]*tbook.Note) {
	for _, t := range targets {
		if !typography.Supported(t) {
			fmt.Printf("Typography: no rules for %s, skipped.\n", t)
			continue
		}
		n := 0
		for _, ch := range chapters {
			n += typography.ApplyParagraphs(ch.Paragraphs, t)
		}
		for _, note := range notes {
			n += typography.ApplyParagraphs(note.Paragraphs, t)
		}
		fmt.Printf("Typography: %d %s cells changed.\n", n, t)
	}
}

// judgeScopeFlagged selects the sentences worth judging when --judge-scope
// flagged: everything lexcheck flagged, everything with low alignment coverage
// (embalign Q below the hybrid threshold, or — for entries with no stored Q —
// locally computed chunk coverage; raw-fallback sentences with no alignment
// land here too), plus a deterministic 5% calibration sample of the rest so a
// judge-miss drift in the skipped population stays measurable. Returns the
// subset and the sample's sources.
func judgeScopeFlagged(cfg *config.Config, sentences []*tbook.Sentence, flaggedSet map[string]bool) ([]*tbook.Sentence, []string) {
	qmin := cfg.EmbQMin
	if qmin == 0 {
		qmin = translate.DefaultEmbQMin
	}
	suspect := map[string]bool{}
	var rest []*tbook.Sentence
	seen := map[string]bool{}
	for _, s := range sentences {
		if seen[s.Src] {
			continue
		}
		seen[s.Src] = true
		if flaggedSet[s.Src] {
			suspect[s.Src] = true
			continue
		}
		lowQ := false
		for _, target := range cfg.Targets {
			tr, ok := s.Tr[target]
			if !ok || tr.Text == "" {
				continue
			}
			q := tr.Q
			if q == 0 {
				q = localCoverage(tr)
			}
			if q < qmin {
				lowQ = true
				break
			}
		}
		if lowQ {
			suspect[s.Src] = true
		} else {
			rest = append(rest, s)
		}
	}
	// Deterministic sample: same book + flags → same sample across runs, so
	// cached verdicts stay valid.
	rng := rand.New(rand.NewSource(1))
	rng.Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })
	nSample := (len(rest) + 19) / 20 // 5%, rounded up
	var sample []string
	for _, s := range rest[:min(nSample, len(rest))] {
		suspect[s.Src] = true
		sample = append(sample, s.Src)
	}
	subset := make([]string, 0, len(suspect))
	for src := range suspect {
		subset = append(subset, src)
	}
	fmt.Printf("Judge scope: %d suspect (lexcheck/low-coverage) + %d calibration sample of %d clean = %d of %d sentences\n",
		len(suspect)-len(sample), len(sample), len(rest), len(suspect), len(seen))
	return subsetBySrc(sentences, subset), sample
}

// reportCalibration prints the judge flag rate inside the random calibration
// sample — the estimate of what the scoped judge is missing in the skipped
// population. A rate well above the suspect set's residual means the scope
// filter is too narrow.
func reportCalibration(sample, flagged []string) {
	if len(sample) == 0 {
		return
	}
	fset := make(map[string]bool, len(flagged))
	for _, src := range flagged {
		fset[src] = true
	}
	n := 0
	for _, src := range sample {
		if fset[src] {
			n++
		}
	}
	fmt.Printf("Judge calibration sample: %d/%d flagged (%.1f%%) among sentences the scope filter considered clean\n",
		n, len(sample), 100*float64(n)/float64(len(sample)))
}

// localCoverage mirrors tbook's assembly-time coverage score for cache entries
// that carry no Q (LLM-aligned ones): the fraction of rendered translation
// words whose chunk maps to ≥1 source word. 0 when nothing is aligned.
func localCoverage(tr tbook.Translation) float64 {
	if tr.Text == "" || len(tr.Align) == 0 {
		return 0
	}
	runes := []rune(tr.Text)
	words, aligned := 0, 0
	for _, c := range tr.Align {
		a, b := c.T[0], c.T[1]
		if a < 0 {
			a = 0
		}
		if b > len(runes) {
			b = len(runes)
		}
		if a >= b {
			continue
		}
		hasLD := false
		for _, r := range runes[a:b] {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasLD = true
				break
			}
		}
		if !hasLD {
			continue
		}
		words++
		if len(c.W) > 0 {
			aligned++
		}
	}
	if words == 0 {
		return 0
	}
	return float64(aligned) / float64(words)
}

// ensureLlamaCppModel resolves an empty --model/LLAMACPP_MODEL against the
// llama.cpp server before any cache math: llama-server serves ONE model and
// ignores the requested id, but cache keys and logs need the real name.
func ensureLlamaCppModel(cfg *config.Config) error {
	if cfg.Provider != config.ProviderLlamaCpp || cfg.Model != "" {
		return nil
	}
	m, err := translate.AdoptServedModel(cfg.BaseURL, cfg.APIKey)
	if err != nil {
		return fmt.Errorf("resolving the llama.cpp model at %s: %w — start "+
			"`llama-server -hf <model>`, or set LLAMACPP_BASE_URL/LLAMACPP_MODEL", cfg.BaseURL, err)
	}
	cfg.Model = m
	if cfg.JudgeModel == "" { // the config-time default ran while Model was empty
		cfg.JudgeModel = m
	}
	fmt.Printf("llama.cpp serves %q — adopted as the model id (set LLAMACPP_MODEL to pin cache keys)\n", m)
	return nil
}

// clientOptions builds the LLM client options shared by every pass
// (translate, escalate, judge), including the backend selection. model and
// temperature vary per pass; everything else comes from the config.
func clientOptions(cfg *config.Config, model string, temperature float64) translate.Options {
	return translate.Options{
		Provider: cfg.Provider, ClaudeBin: cfg.ClaudeBin,
		BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, Model: model,
		Referer: cfg.Referer, Title: cfg.Title,
		Temperature: temperature, JSONMode: cfg.JSONMode,
		MaxRetries: cfg.MaxRetries, Timeout: cfg.Timeout,
		ProviderSort: cfg.ProviderSort, ProviderOrder: cfg.ProviderOrder,
		Stats: statsLog,
		// In-flight batches of a ":batch" model are journaled beside the cache,
		// so the re-run after an interrupted wait collects them.
		BatchDir: filepath.Join(cfg.CacheDir, "batches"),
		OnBatch:  reportBatch,
	}
}

// reportBatch shows one step of a batch's life on the terminal and, with
// --progress-file, to the supervisor: without it a batch phase looks dead for
// as long as the provider takes.
func reportBatch(e translate.BatchEvent) {
	fmt.Printf("\n[%s] %s\n", time.Now().Format("15:04:05"), e)
	if e.Phase == "" {
		return
	}
	info := progress.BatchInfo{ID: e.ID, Status: e.Status, Done: e.Completed, Total: e.Requests}
	if !e.ExpiresAt.IsZero() {
		info.ExpiresAt = e.ExpiresAt.UTC().Format(time.RFC3339)
	}
	progressLog.Batch(e.Phase, info)
}

// checkPassKeys fails early when the judge or escalator runs on another
// metered backend whose API key is missing.
func checkPassKeys(cfg *config.Config) error {
	for _, p := range []struct {
		on       bool
		flag, pv string
	}{
		{cfg.Judge, "--judge-provider", cfg.JudgeProvider},
		{cfg.EscalateModel != "", "--escalate-provider", cfg.EscalateProvider},
	} {
		if !p.on || p.pv == cfg.Provider || (p.pv != config.ProviderOpenRouter && p.pv != config.ProviderGonka) {
			continue
		}
		if _, key := config.Endpoint(p.pv); key == "" {
			return fmt.Errorf("%s %s: its API key (%s_API_KEY) is not set", p.flag, p.pv, strings.ToUpper(p.pv))
		}
	}
	return nil
}

// clientOptionsVia is clientOptions on the judge's or escalator's own backend
// (--judge-provider / --escalate-provider): same limits, that endpoint and key.
func clientOptionsVia(cfg *config.Config, provider, model string, temperature float64) translate.Options {
	o := clientOptions(cfg, model, temperature)
	if provider != "" && provider != cfg.Provider {
		o.Provider = provider
		o.BaseURL, o.APIKey = config.Endpoint(provider)
	}
	return o
}

// lexDictLoader supplies per-target lexcheck dictionaries for the hybrid
// align gate, caching loads. A missing lexicon disables the lexcheck part of
// the gate for that target (the coverage threshold still applies).
func lexDictLoader(cfg *config.Config) func(target string) *lexcheck.Dict {
	dicts := map[string]*lexcheck.Dict{}
	return func(target string) *lexcheck.Dict {
		if d, ok := dicts[target]; ok {
			return d
		}
		d, err := lexcheck.Load(cfg.LexiconDir, cfg.Source, target)
		if err != nil || d == nil {
			fmt.Printf("[%s] no lexicon (%v) — the hybrid gate uses alignment coverage only "+
				"and the glossary mines names only\n", target, err)
			d = nil
		}
		dicts[target] = d
		return d
	}
}

// glossLexicon adapts a lexcheck dictionary to the glossary miner's interface,
// turning a nil *Dict into a nil interface — assigning the typed nil directly
// would make `Lexicon != nil` true and panic on the first lookup.
func glossLexicon(d *lexcheck.Dict) translate.Lexicon {
	if d == nil {
		return nil
	}
	return d
}

// openGlossary launches the editor for the glossary sidecar. Indirected
// through a var so tests can exercise --only-glossary without spawning one.
var openGlossary = openInDefaultApp

// openInDefaultApp opens path (the glossary JSON, for the user to edit before
// translating) without blocking on the app closing. It prefers the VS Code
// CLI when available — a plain OS "open" can silently no-op (Windows with no
// .json association registered) or, worse, launch a synchronous "how do you
// want to open this?" resolution that never returns — so it is only the
// fallback, not the primary mechanism.
func openInDefaultApp(path string) error {
	if codeBin, err := exec.LookPath("code"); err == nil {
		return exec.Command(codeBin, path).Start()
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", path)
	case "darwin":
		cmd = exec.Command("open", path)
	default:
		cmd = exec.Command("xdg-open", path)
	}
	return cmd.Start()
}

// mergeTargets returns the existing target list followed by any requested
// targets not already present — the final manifest targetLangs when adding a
// language to an existing .tbook. Order is stable: existing first, then new.
func mergeTargets(existing, requested []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(existing)+len(requested))
	for _, group := range [][]string{existing, requested} {
		for _, t := range group {
			if t != "" && !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	return out
}

// runLexcheck statically scores every translated sentence against the
// bilingual lexicon (free, offline; see internal/lexcheck) and returns the
// flagged sources. Skipped with a notice when no lexicon file exists for the
// language pair.
func runLexcheck(cfg *config.Config, sentences []*tbook.Sentence) []string {
	seen := map[string]bool{}
	var flagged []string
	for _, target := range cfg.Targets {
		for _, src := range runLexcheckTarget(cfg, sentences, target) {
			if !seen[src] {
				seen[src] = true
				flagged = append(flagged, src)
			}
		}
	}
	if len(flagged) > 0 {
		sort.Strings(flagged)
		path := cfg.Out + ".lexflagged.json"
		if err := translate.WriteFlagged(path, flagged); err == nil {
			fmt.Printf("Lexcheck flags written to %s (all targets)\n", path)
		}
	}
	return flagged
}

// runLexcheckTarget checks one language pair. Every target is checked: a
// multi-target run that stopped at the first one left the other languages
// unexamined — that is how a book shipped with Russian in six Latin targets
// (bench-quality/reports/four-model-bench-2026-08.md §8).
func runLexcheckTarget(cfg *config.Config, sentences []*tbook.Sentence, target string) []string {
	dict, err := lexcheck.Load(cfg.LexiconDir, cfg.Source, target)
	if err != nil {
		fmt.Printf("lexcheck: %v — skipped\n", err)
		return nil
	}
	if dict == nil {
		fmt.Printf("lexcheck: no lexicon %s — skipped (run tools/fetch-lexicons.sh)\n",
			lexcheck.Path(cfg.LexiconDir, cfg.Source, target))
		return nil
	}
	var flagged []string
	seen := map[string]bool{}
	checked, lowSupport, shiftPattern := 0, 0, 0
	for _, s := range sentences {
		if seen[s.Src] {
			continue
		}
		seen[s.Src] = true
		r := dict.CheckSentence(s, target)
		if r.Covered == 0 {
			continue
		}
		checked++
		if !r.Flagged {
			continue
		}
		if r.Reason == "low-support" {
			lowSupport++
		} else {
			shiftPattern++
		}
		flagged = append(flagged, s.Src)
	}
	fmt.Printf("Lexcheck [%s] (%d headwords): %d checked, %d flagged (%d low-support, %d shift-pattern)\n",
		target, dict.Entries(), checked, len(flagged), lowSupport, shiftPattern)
	sort.Strings(flagged)
	return flagged
}

// subsetBySrc returns the unique sentences whose source is in srcs.
// nsModel is the model component every cache namespace of this run builds on:
// the model id plus the translate-prompt variant ("" for production).
func nsModel(cfg *config.Config) string {
	return translate.BaseModel(cfg.Model) + translate.TranslateVariant(cfg.Expressions, cfg.NoMirror)
}

// finalModel is the cache namespace of the FINAL aligned entry: the glossary
// namespace, plus the repair marker when the run proofreads — an alignment of
// proofread text must never answer for an unrepaired run.
func finalModel(cfg *config.Config, cacheModel string) string {
	if cfg.Repair {
		return translate.RepairCacheModel(cacheModel, cfg.RepairContext)
	}
	return cacheModel
}

// glossaryNS is one target language's enforced glossary and the cache namespace
// it implies. Every target needs its own: a glossary lists source→TARGET terms,
// so enforcing one language's list while translating into another instructs the
// model, term by term, to write in the wrong language.
type glossaryNS struct {
	target     string
	path       string // user-editable sidecar
	scope      translate.GlossaryScope
	entries    []translate.GlossEntry
	cacheModel string // model id + glossary hash: the cache namespace
	needsBuild bool   // no usable sidecar yet, so the glossary pass must run
}

// resolveGlossaries prepares one namespace per target, loading each sidecar that
// already exists (offline, no LLM). A target whose file is missing or belongs to
// another book is marked for the glossary pass; with --no-glossary every target
// keeps the plain model namespace.
func resolveGlossaries(cfg *config.Config, title, author string, nSentences int,
	lex func(string) *lexcheck.Dict) []*glossaryNS {
	wantGlossary := cfg.Glossary || cfg.OnlyGlossary
	out := make([]*glossaryNS, 0, len(cfg.Targets))
	for _, target := range cfg.Targets {
		g := &glossaryNS{target: target, cacheModel: nsModel(cfg)}
		g.scope = translate.GlossaryScope{
			Source: cfg.Source, Target: target,
			Title: title, Author: author, Sentences: nSentences,
		}
		g.path = translate.GlossaryFilePath(cfg.Out, g.scope)
		if wantGlossary {
			g.needsBuild = true
			if !(cfg.OnlyGlossary && cfg.Force) { // --only-glossary --force: discard and rebuild
				if entries, lerr := translate.LoadGlossaryFile(g.path, g.scope); lerr == nil {
					// The hash must be known before the pending count: it
					// namespaces the cache, and a file-supplied glossary needs
					// no LLM to produce it. The gates run FIRST, for the same
					// reason: a sidecar is loaded verbatim, so nothing else ever
					// examined a hand-edited or carried-over entry.
					g.entries, g.needsBuild = entries, false
					if gateGlossary(cfg, g, lex) {
						if werr := translate.WriteGlossaryFile(g.path, g.scope, g.entries); werr != nil {
							fmt.Printf("Glossary [%s]: couldn't rewrite %s (%v)\n", g.target, g.path, werr)
						}
					}
				} else if !errors.Is(lerr, fs.ErrNotExist) {
					fmt.Printf("Glossary: ignoring %s (%v) — rebuilding\n", g.path, lerr)
				}
			}
		}
		out = append(out, g)
	}
	return out
}

// gateGlossary applies the entry gates to one target's glossary, whatever
// produced it, and sets the cache namespace from what survives. It reports
// whether the glossary changed, so a sidecar is only rewritten when it did.
//
// Two gates, both closing a measured defect. The script gate drops a rendering
// written in a script the target does not use — an en→ru glossary enforced on
// six Latin targets put Russian into 55-73% of their sentences, and five
// self-equal Latin entries tripled Latin leakage into Russian. The suspect gate
// only MARKS: a one-word rendering the bilingual lexicon does not know while it
// knows a spelling a letter or two away (`escritoire → эскртуар`, 27 hits). A
// marked entry is still enforced — a dictionary does not get to overrule a
// book's own terminology — but it loses the proofreader's never-change
// protection, which is what made the typo survive all nine of its occurrences.
func gateGlossary(cfg *config.Config, g *glossaryNS, lex func(string) *lexcheck.Dict) bool {
	var dict translate.SuspectLexicon
	if lex != nil {
		if d := lex(g.target); d != nil {
			dict = d
		}
	}
	before := translate.GlossHash(g.entries) + "|" + suspectDigest(g.entries)
	kept, dropped := translate.GateGlossary(g.entries, cfg.Source, g.target, dict)
	translate.ReportGlossDrops(g.target, dropped)
	g.entries = kept
	g.cacheModel = translate.CacheKeyModel(nsModel(cfg), translate.GlossHash(kept))
	if sus := translate.Suspects(kept); len(sus) > 0 {
		fmt.Printf("Glossary [%s]: %d suspect rendering(s) — the lexicon knows a near spelling; "+
			"kept enforced, but the proofread pass may correct them\n", g.target, len(sus))
		for _, e := range sus {
			fmt.Printf("  %q → %q (lexicon has %q)\n", e.Src, e.Tgt, e.Suspect)
		}
	}
	return before != translate.GlossHash(kept)+"|"+suspectDigest(kept)
}

// suspectDigest is the marked-entry set, for the changed check above.
func suspectDigest(entries []translate.GlossEntry) string {
	var sb strings.Builder
	for _, e := range entries {
		if e.Suspect != "" {
			sb.WriteString(e.Src + "=" + e.Suspect + ";")
		}
	}
	return sb.String()
}

// runInvalidate clears the cached artifacts of the listed sentences and exits,
// so the next run redoes exactly them (with a stronger model, a fixed glossary,
// whatever the report asked for). It deletes in the namespaces THIS
// configuration reads — per target, glossary hash included — because a book
// translated with the glossary on (the default) stores nothing under the plain
// model id, and the proofread text and repair-marked alignment live in
// namespaces of their own.
//
// The file may be a JSON array of source sentences (what the lexcheck and judge
// reports write) or an object of {target: [sentences]} (what the language report
// writes), in which case only the named targets are cleared.
func runInvalidate(cfg *config.Config, glossaries []*glossaryNS, sentences []*tbook.Sentence) error {
	byTarget, err := loadInvalidateList(cfg.Invalidate, cfg.Targets)
	if err != nil {
		return fmt.Errorf("read --invalidate file: %w", err)
	}
	total, listed := 0, 0
	for _, g := range glossaries {
		srcs := byTarget[g.target]
		if len(srcs) == 0 {
			continue
		}
		listed += len(srcs)
		total += cache.Invalidate(cfg.CacheDir, srcs, []string{g.target}, cfg.Source,
			g.cacheModel, finalModel(cfg, g.cacheModel), repairModel(cfg, g.cacheModel))
	}
	fmt.Printf("Invalidated %d cache file(s) for %d (sentence,language) pair(s) — re-run to redo them.\n",
		total, listed)
	if total == 0 && listed > 0 {
		fmt.Println("Nothing matched: the flags must come from a run with the same model, " +
			"glossary and --repair/--context settings as this command.")
	}
	return nil
}

// runLangcheck flags translations that are not in the target language at all
// (see internal/langcheck) and writes the report next to the output. Free and
// offline; it is the only gate that sees a wrong-language answer, which
// validation, the alignment q-score and lexcheck all pass as fine.
func runLangcheck(cfg *config.Config, sentences []*tbook.Sentence) {
	flags := langcheck.Check(sentences, cfg.Source, cfg.Targets, langcheck.Options{})
	if len(flags) == 0 {
		fmt.Printf("Language check: clean (%s → %s)\n", cfg.Source, strings.Join(cfg.Targets, ","))
		return
	}
	for _, sum := range langcheck.Summarize(flags, cfg.Targets) {
		parts := make([]string, 0, len(sum.Kinds))
		for _, kind := range []string{langcheck.KindForeignScript, langcheck.KindUntranslated,
			langcheck.KindDuplicateTarget} {
			if n := sum.Kinds[kind]; n > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", n, kind))
			}
		}
		fmt.Printf("Language check [%s]: %d flagged (%s)\n", sum.Target, sum.Total,
			strings.Join(parts, ", "))
	}
	path := cfg.Out + ".langflagged.json"
	if err := writeJSONFile(path, langcheck.SrcsByTarget(flags)); err != nil {
		fmt.Printf("Language check: couldn't write %s (%v)\n", path, err)
		return
	}
	fmt.Printf("Language flags written to %s — repair with --invalidate %s, then re-run\n", path, path)
	if detail := cfg.Out + ".langflagged.detail.json"; writeJSONFile(detail, flags) == nil {
		fmt.Printf("  (per-sentence evidence: %s)\n", detail)
	}
}

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// pendingFinal counts the (sentence,target) pairs with no cached FINAL entry
// for THIS run's settings — the work that stands between the cache and an
// assembled book. It must count in the namespace assembly later READS from:
// with --repair that is the proofread-marked one, so adding the pass to an
// already-translated book sees the pass as work instead of reporting the book
// as fully cached and assembling it empty.
func pendingFinal(cfg *config.Config, sentences []*tbook.Sentence, targets []string, cacheModel string) int {
	return translate.CountPending(sentences, targets, cfg.CacheDir, cfg.Source,
		finalModel(cfg, cacheModel), cfg.Force)
}

// pendingRaw counts pairs with no cached pass-1 translation, pendingRepair the
// ones with no cached proofread rewrite (always 0 when the run does not
// proofread). pendingText is the larger of the two: the sentences that still
// need an LLM TEXT pass, which with --align-mode emb (local aligner) is the
// whole API bill.
func pendingRaw(cfg *config.Config, sentences []*tbook.Sentence, targets []string, cacheModel string) int {
	return translate.CountPendingTranslate(sentences, targets, cfg.CacheDir, cfg.Source,
		cacheModel, cfg.Force)
}

func pendingRepair(cfg *config.Config, sentences []*tbook.Sentence, targets []string, cacheModel string) int {
	return translate.CountPendingRepair(sentences, targets, cfg.CacheDir, cfg.Source,
		repairModel(cfg, cacheModel), cfg.Force)
}

func pendingText(cfg *config.Config, sentences []*tbook.Sentence, targets []string, cacheModel string) int {
	return max(pendingRaw(cfg, sentences, targets, cacheModel),
		pendingRepair(cfg, sentences, targets, cacheModel))
}

// pendingPhaseVerb names the first phase that actually needs the LLM, so a
// re-run over a filled cache does not announce "Translating" when every raw
// translation is already there and only the proofread or align pass is left.
func pendingPhaseVerb(cfg *config.Config, sentences []*tbook.Sentence, glossaries []*glossaryNS) string {
	verb := "Aligning"
	for _, g := range glossaries {
		if pendingRaw(cfg, sentences, []string{g.target}, g.cacheModel) > 0 {
			return "Translating"
		}
		if pendingRepair(cfg, sentences, []string{g.target}, g.cacheModel) > 0 {
			verb = "Proofreading"
		}
	}
	return verb
}

// repairModel is the cache namespace of the PROOFREAD text — empty when the run
// does not proofread, so the cache fallback reads the raw translation instead.
func repairModel(cfg *config.Config, cacheModel string) string {
	if !cfg.Repair {
		return ""
	}
	return translate.RepairTextCacheModel(cacheModel, cfg.RepairContext)
}

func subsetBySrc(sentences []*tbook.Sentence, srcs []string) []*tbook.Sentence {
	set := make(map[string]bool, len(srcs))
	for _, src := range srcs {
		set[src] = true
	}
	var subset []*tbook.Sentence
	seen := map[*tbook.Sentence]bool{}
	for _, s := range sentences {
		if set[s.Src] && !seen[s] {
			seen[s] = true
			subset = append(subset, s)
		}
	}
	return subset
}

// runJudge judges every translated sentence, reports the verdict spread, and
// writes flagged sources to <out>.flagged.json (the --invalidate format). With
// --judge-invalidate the flagged cache entries are cleared immediately, so the
// very next run re-translates them (e.g. with a stronger --model). Returns the
// flagged source sentences.
func runJudge(ctx context.Context, cfg *config.Config, glossaries []*glossaryNS,
	sentences []*tbook.Sentence) ([]string, error) {
	jc := translate.NewClient(clientOptionsVia(cfg, cfg.JudgeProvider, cfg.JudgeModel, 0))
	fmt.Printf("Judging translations via %s ...\n", cfg.JudgeModel)
	// Judge batches are smaller than translate batches: each item carries the
	// full alignment, and verdict quality drops with oversized prompts (capped
	// at 16 so a big --batch-size doesn't degrade verdicts).
	batch := max(1, min(16, cfg.BatchSize/2))
	rep, err := translate.Judge(ctx, jc, cfg.CacheDir, cfg.Source, cfg.Targets, sentences, batch, cfg.Concurrency, progressLog)
	if err != nil {
		return nil, err
	}
	fmt.Printf("Judge: %d checked, %d flagged, %d unjudged\n", rep.Checked, rep.Flagged, rep.Unjudged)
	if len(rep.Reasons) > 0 {
		type rc struct {
			why string
			n   int
		}
		var rcs []rc
		for w, n := range rep.Reasons {
			rcs = append(rcs, rc{w, n})
		}
		sort.Slice(rcs, func(i, j int) bool { return rcs[i].n > rcs[j].n })
		for _, r := range rcs {
			fmt.Printf("  %5d × %s\n", r.n, r.why)
		}
	}
	if len(rep.FlaggedSrcs) == 0 {
		return nil, nil
	}
	sort.Strings(rep.FlaggedSrcs)
	flaggedPath := cfg.Out + ".flagged.json"
	if err := translate.WriteFlagged(flaggedPath, rep.FlaggedSrcs); err != nil {
		return nil, fmt.Errorf("write flagged list: %w", err)
	}
	fmt.Printf("Flagged sources written to %s\n", flaggedPath)
	if cfg.JudgeInvalidate {
		n := 0
		for _, g := range glossaries {
			n += cache.Invalidate(cfg.CacheDir, rep.FlaggedSrcs, []string{g.target}, cfg.Source,
				g.cacheModel, finalModel(cfg, g.cacheModel), repairModel(cfg, g.cacheModel))
		}
		fmt.Printf("Invalidated %d cache file(s) — re-run (optionally with a stronger --model) to redo them.\n", n)
	} else if cfg.EscalateModel == "" {
		fmt.Printf("Re-do them with: convert --invalidate %s && convert …\n", flaggedPath)
	}
	return rep.FlaggedSrcs, nil
}

// loadSrcList reads source sentences from a file: a JSON array of strings, or
// (fallback) one non-empty source sentence per line.
// loadInvalidateList reads a --invalidate file in either shape: a JSON array of
// source sentences (lexcheck/judge reports), which applies to every target of
// this run, or an object {target: [sentences]} (the language report), which
// applies per target.
func loadInvalidateList(path string, targets []string) (map[string][]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var byTarget map[string][]string
	if json.Unmarshal(b, &byTarget) == nil {
		return byTarget, nil
	}
	var srcs []string
	if err := json.Unmarshal(b, &srcs); err != nil {
		return nil, fmt.Errorf("want a JSON array of sentences or an object of {language: [sentences]}: %w", err)
	}
	out := make(map[string][]string, len(targets))
	for _, t := range targets {
		out[t] = srcs
	}
	return out, nil
}

func loadSrcList(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var arr []string
	if json.Unmarshal(b, &arr) == nil {
		out := arr[:0]
		for _, s := range arr {
			if s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	}
	var lines []string
	for ln := range strings.SplitSeq(string(b), "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	return lines, nil
}

func status(r tbook.Report) string {
	if r.OK() {
		return "OK"
	}
	if r.OffsetErrors > 0 || r.StructErrors > 0 {
		return "PROBLEM"
	}
	return "OK (some sentences untranslated)"
}

// estimateOut is the --estimate JSON schema. It is a machine contract (the
// web service parses it) — extend it, never rename fields.
type estimateOut struct {
	Title            string   `json:"title"`
	Author           string   `json:"author"`
	DetectedLanguage *string  `json:"detectedLanguage"` // null when the book carries no language metadata
	Chapters         int      `json:"chapters"`
	Sentences        int      `json:"sentences"`     // prose + caption + table-cell sentences fed to translation
	NoteSentences    int      `json:"noteSentences"` // footnote sentences (citations included)
	Words            int      `json:"words"`         // same whitespace-token approximation --dry-run reports
	Chars            int      `json:"chars"`         // rune count of every source sentence, notes included
	Warnings         []string `json:"warnings"`
}

// runEstimate is the --estimate mode: parse + segment (the same path as
// --dry-run — no API calls, no key, no python) and print exactly one JSON
// object to stdout. Everything else stays off stdout.
func runEstimate(cfg *config.Config) error {
	var book *epub.Book
	var err error
	switch lower := strings.ToLower(cfg.Input); {
	case strings.HasSuffix(lower, ".fb2") || strings.HasSuffix(lower, ".fb2.zip"):
		book, err = fb2.Parse(cfg.Input)
		if err != nil {
			return fmt.Errorf("parse fb2: %w", err)
		}
	case strings.HasSuffix(lower, ".tbook"):
		return fmt.Errorf("--estimate takes a source book (.epub/.fb2), not a .tbook")
	default:
		book, err = epub.ParseOpts(cfg.Input, epub.Options{
			SkipMatter: !cfg.KeepMatter,
			SkipExtra:  cfg.SkipFiles,
			NoImages:   cfg.NoImages,
			NoNotes:    cfg.NoNotes,
		})
		if err != nil {
			return fmt.Errorf("parse epub: %w", err)
		}
	}
	chapters := book.Chapters
	if cfg.LimitChapters > 0 && cfg.LimitChapters < len(chapters) {
		chapters = chapters[:cfg.LimitChapters]
	}
	outChapters, sentences := segment.BuildSentenceObjects(chapters, cfg.Source)
	_, noteSents, citeSents := segment.BuildNotes(book.Notes, cfg.Source)

	est := estimateOut{
		Title:         book.Title,
		Author:        book.Author,
		Chapters:      len(outChapters),
		Sentences:     len(sentences),
		NoteSentences: len(noteSents) + len(citeSents),
		Warnings:      append([]string{}, book.Warnings...), // [] not null in the JSON
	}
	for _, s := range sentences {
		est.Words += len(s.Words)
		est.Chars += utf8.RuneCountInString(s.Src)
	}
	for _, s := range noteSents {
		est.Chars += utf8.RuneCountInString(s.Src)
	}
	for _, s := range citeSents {
		est.Chars += utf8.RuneCountInString(s.Src)
	}
	if lang := normalizeLang(book.Language); lang != "" {
		est.DetectedLanguage = &lang
	} else {
		est.Warnings = append(est.Warnings, "no language metadata found")
	}
	b, err := json.MarshalIndent(est, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// iso3to2 maps the ISO 639-2 codes seen in real book metadata to ISO 639-1.
var iso3to2 = map[string]string{
	"eng": "en", "deu": "de", "ger": "de", "fra": "fr", "fre": "fr",
	"rus": "ru", "spa": "es", "ita": "it", "por": "pt", "nld": "nl",
	"dut": "nl", "pol": "pl", "ukr": "uk", "tur": "tr",
}

// normalizeLang reduces a metadata language tag to its lowercase primary
// subtag ("en-US" → "en", "eng" → "en"); "" when absent or unusable.
func normalizeLang(tag string) string {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	for _, r := range tag {
		if r < 'a' || r > 'z' {
			return ""
		}
	}
	switch tag {
	case "und", "mul", "zxx", "mis": // ISO 639 "no specific language" codes
		return ""
	}
	if two, ok := iso3to2[tag]; ok {
		return two
	}
	if len(tag) < 2 || len(tag) > 3 {
		return ""
	}
	return tag
}

func printDryRun(sentences []*tbook.Sentence, chapters []tbook.Chapter, notes map[string]*tbook.Note) {
	fmt.Println("\n--- sample (first 6 sentences) ---")
	for i, s := range sentences {
		if i >= 6 {
			break
		}
		fmt.Printf("  • %s\n", s.Src)
	}
	var glued []*tbook.Sentence
	for _, s := range sentences {
		if strings.Contains(s.Src, "…") {
			glued = append(glued, s)
			if len(glued) >= 3 {
				break
			}
		}
	}
	if len(glued) > 0 {
		fmt.Println("\n--- ellipsis sentences (missing-space check) ---")
		for _, s := range glued {
			fmt.Printf("  • %s\n", s.Src)
		}
	}
	titles := make([]string, 0, len(chapters))
	for i, c := range chapters {
		if i >= 8 {
			titles = append(titles, "...")
			break
		}
		titles = append(titles, c.Title)
	}
	fmt.Printf("\nChapters: %s\n", strings.Join(titles, ", "))

	// Formatting fidelity: paragraph roles, inline emphasis, figures, tables,
	// footnote markers.
	roles := map[string]int{}
	emphSentences, emphSpans, markers := 0, 0, 0
	figures, tables := 0, 0
	for _, c := range chapters {
		figures += len(c.Figures)
		tables += len(c.Tables)
		for i, para := range c.Paragraphs {
			role := tbook.RoleBody
			if i < len(c.ParagraphStyles) && c.ParagraphStyles[i] != "" {
				role = c.ParagraphStyles[i]
			}
			roles[role]++
			for _, s := range para {
				if len(s.Spans) > 0 {
					emphSentences++
					emphSpans += len(s.Spans)
				}
				markers += len(s.Notes)
			}
		}
	}
	citations := 0
	for _, n := range notes {
		if n.Kind == tbook.NoteKindCitation {
			citations++
		}
	}
	fmt.Printf("Formatting: %d subtitle, %d heading, %d sceneBreak paragraphs; "+
		"%d sentences with emphasis (%d spans)\n",
		roles[tbook.RoleSubtitle], roles[tbook.RoleHeading], roles[tbook.RoleSceneBreak],
		emphSentences, emphSpans)
	fmt.Printf("Content: %d figures, %d tables, %d note markers → %d notes (%d citations)\n",
		figures, tables, markers, len(notes), citations)
}
