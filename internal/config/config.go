// Package config resolves runtime configuration from (in increasing
// precedence) built-in defaults, a .env file, process environment variables,
// and command-line flags.
package config

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Config is the fully resolved configuration for one run.
type Config struct {
	Input string // positional EPUB path
	Out   string

	// Format is the .tbook format version to write: FormatV2 (default) or
	// FormatV1. Version 2 is assembled from the same in-memory model at write
	// time (internal/tbook/v2/migrate) and enriched with the run's gate state.
	Format string

	// Provider selects the LLM backend: "openrouter" (metered HTTP API,
	// needs OPENROUTER_API_KEY), "gonka" (the proxy.gonka.gg gateway to the
	// Gonka decentralized compute network — OpenAI-compatible, needs
	// GONKA_API_KEY, near-free per token), "claude" (the `claude` CLI in
	// print mode — runs on the user's Claude subscription, no API key, no
	// per-token cost), "ollama" (a local model served by Ollama's
	// OpenAI-compatible API — free and offline, no key; needs `ollama serve`
	// + a pulled model), or "llamacpp" (a local llama.cpp `llama-server`,
	// also OpenAI-compatible; serves ONE model and ignores the requested id —
	// with no LLAMACPP_MODEL set, the served model's name is adopted for
	// cache keys and logs).
	Provider  string
	ClaudeBin string // claude CLI path; "" = "claude" from $PATH

	APIKey  string
	BaseURL string
	Model   string
	Referer string
	Title   string

	// OpenRouter provider routing (see internal/translate.Options).
	ProviderSort  string   // "throughput" | "latency" | "price" | "" (default routing)
	ProviderOrder []string // pin providers by slug, priority order

	Source  string
	Targets []string

	BatchSize   int
	AlignBatch  int // align-pass batch size; 0 = BatchSize/4 (small batches curb positional drift)
	Concurrency int
	MaxRetries  int
	Temperature float64
	Timeout     time.Duration
	JSONMode    bool

	CacheDir      string
	LimitChapters int
	DryRun        bool
	Estimate      bool // parse + segment only; print one JSON estimate object to stdout, exit
	Force         bool
	Verbose       bool

	// Content extraction.
	KeepMatter    bool     // keep front/back matter (cover page, synopsis, credits, index)
	SkipFiles     []string // extra title/filename patterns to skip
	NoImages      bool     // drop body images
	NoNotes       bool     // drop footnotes entirely
	SkipCitations bool     // don't translate citation-kind notes (kept untranslated)

	// Quality passes.
	Glossary        bool   // build a book glossary and enforce it during translation (default on; --no-glossary disables)
	GlossaryGender  bool   // annotate glossary persons with gender so the target agrees with them (default on for targets that mark gender; --no-glossary-gender disables)
	OnlyGlossary    bool   // build/load the glossary, write it to <out>.glossary.<src>-<tgt>.json and open it for editing, then exit before translating (with Force: rebuild it, discarding edits)
	Repair          bool   // proofread pass between translate and align (default on for gonka only; --repair/--no-repair override)
	RepairContext   int    // with the proofread pass: send the N preceding sentences (+ their translations) as read-only context; 0 = off, 2 = measured best, 1 = never (see README)
	Judge           bool   // run the semantic verification pass after translating
	JudgeModel      string // model for the judge pass (default: same as Model)
	JudgeScope      string // "flagged" (default): judge only lexcheck-flagged + low-coverage sentences + a small calibration sample | "all"
	JudgeInvalidate bool   // immediately clear cache for judge-flagged sentences
	EscalateModel   string // with --judge/--lexcheck: redo flagged sentences with this stronger model, in place
	Lexcheck        bool   // static dictionary-based drift check
	LexiconDir      string // directory of compact lexicons (tools/fetch-lexicons.sh)
	// LangcheckGate makes the wrong-language check a gate rather than a report:
	// flagged cells are re-translated before anything else consumes them, and
	// what still fails ships untranslated (v1) or badged wrongLang (v2).
	// --langcheck-gate=false keeps the old report-only behaviour.
	LangcheckGate bool
	// Typography runs the deterministic punctuation pass (internal/typography)
	// over ru/de/fr translations at assembly. On by default; --typography=false disables it.
	Typography bool

	// JudgeProvider / EscalateProvider run the judge / escalation on another
	// backend than --provider (e.g. translate on gonka, judge on OpenRouter).
	// Resolved to Provider when not given.
	JudgeProvider    string
	EscalateProvider string

	// StatsPath, when set, appends one JSONL record per LLM request attempt
	// (latency, status, tokens, cost, provider) for offline analysis.
	StatsPath string

	// ProgressFile, when set, appends machine-readable NDJSON progress events
	// during a real conversion (see internal/progress) for an external
	// supervisor to tail.
	ProgressFile string

	// Alignment pass. "hybrid" (default) = local embedding aligner with LLM
	// fallback for gated sentences; "emb" = embedding aligner only; "llm" =
	// LLM align pass (see the speed report in issue #2 and tools/embalign-setup.sh).
	// AlignModeExplicit records whether the user chose the mode (flag or env):
	// an explicit emb/hybrid fails hard when the aligner can't start, while the
	// hybrid default degrades to llm with a notice.
	AlignMode         string
	AlignModeExplicit bool
	EmbPython         string  // interpreter for tools/embalign.py ("" = auto: EMBALIGN_PYTHON, .venv-embalign, python3)
	EmbScript         string  // aligner script path
	EmbModel          string  // HF encoder id
	EmbLayer          int     // hidden layer for token embeddings
	EmbMethod         string  // argmax | itermax | itermax-guarded | itermax-silent | itermax-silent-cc
	EmbQMin           float64 // hybrid gate: coverage threshold below which the LLM re-aligns

	// UnitsFile is EXPERIMENTAL (research-only, empty in production): a probe
	// JSON file ([{"src":…, "expr":…}]) naming known multi-word expressions,
	// whose source word spans ride along with each embedding-align request so
	// every word of an expression taps the group it rendered as. Inert unless
	// the aligner child also has EMBALIGN_UNIT_GLUE set. See
	// embalign.LoadUnitsFile.
	UnitsFile string

	// Expressions runs the source-side expression pass (idioms, phrasal verbs,
	// fixed expressions) and feeds its tags to the translate prompt. NoMirror
	// drops the translate prompt's mirror-the-source clause. Both are
	// experimental, off by default, and namespace the translation cache.
	Expressions bool
	NoMirror    bool

	// Invalidate, if set, names a file of source sentences whose cached
	// translation+alignment should be cleared (verify/QA loop); the run then exits.
	Invalidate string
}

// Load parses flags + environment (.env already loaded) into a Config.
func Load(args []string) (*Config, error) {
	// Load .env from the current dir if present; never overrides real env vars.
	_ = godotenv.Load()

	fs := flag.NewFlagSet("convert", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: convert <book.epub|book.fb2|book.tbook> -o <book.tbook> [flags]\n\n"+
			"Translate an EPUB or FB2 into a .tbook archive — via OpenRouter (metered), the\n"+
			"claude CLI on your Claude subscription (--provider claude), or a local model\n"+
			"(--provider ollama or llamacpp) — or add a target\n"+
			"language to an existing .tbook (given as input; existing translations kept).\n"+
			"Configuration is read from .env (see .env.example), overridable by these flags.\n\nFlags:\n")
		fs.PrintDefaults()
	}

	var (
		out, outShort       string
		target, targetShort string
		source, sourceShort string
		verbose, verboseSh  bool
	)
	fs.StringVar(&out, "out", "", "output .tbook path (default: input with .tbook extension)")
	fs.StringVar(&outShort, "o", "", "shorthand for --out")
	fs.StringVar(&target, "target", envOr("TARGET_LANG", "ru"), "target language code(s), comma-separated")
	fs.StringVar(&targetShort, "t", "", "shorthand for --target")
	fs.StringVar(&source, "source", envOr("SOURCE_LANG", "en"), "source language code")
	fs.StringVar(&sourceShort, "s", "", "shorthand for --source")
	provider := fs.String("provider", envOr("PROVIDER", "openrouter"),
		"LLM backend: openrouter (metered API) | gonka (proxy.gonka.gg gateway; near-free) | claude (claude CLI on your Claude subscription; no API key) | ollama, llamacpp (local server; no key)")
	model := fs.String("model", "",
		"model id (default: MODEL env or "+defaultOpenRouterModel+" for openrouter; GONKA_MODEL env or "+defaultGonkaModel+" for gonka; CLAUDE_MODEL env or "+defaultClaudeModel+" for claude; OLLAMA_MODEL env or "+defaultOllamaModel+" for ollama; LLAMACPP_MODEL env or the served model for llamacpp). An OpenRouter id ending in :batch runs through the asynchronous Batch API: half price, hours of latency, safe to interrupt and re-run")
	cacheDir := fs.String("cache-dir", envOr("CACHE_DIR", ".tbook_cache"), "translation cache directory")
	batchSize := fs.Int("batch-size", envInt("BATCH_SIZE", 16), "sentences per API request")
	alignBatch := fs.Int("align-batch", envInt("ALIGN_BATCH", 0), "sentences per ALIGN request (0 = batch-size/4; small align batches curb positional drift)")
	concurrency := fs.Int("concurrency", envInt("CONCURRENCY", 32), "parallel API requests (gemini via OpenRouter took 48 with zero 429s; lower for :free models)")
	maxRetries := fs.Int("max-retries", envInt("MAX_RETRIES", 4), "per-request retry attempts")
	limit := fs.Int("limit-chapters", 0, "only convert the first N chapters (0 = all)")
	dryRun := fs.Bool("dry-run", false, "parse + segment only; no API calls, no output")
	estimate := fs.Bool("estimate", false, "parse + segment only; print a single JSON object (title, author, detected language, chapters/sentences/words/chars) to stdout and exit — no API calls, no key needed")
	format := fs.String("format", envOr("FORMAT", FormatV2), "output .tbook format version: v2 (default) | v1")
	force := fs.Bool("force", false, "force re-translation, ignoring cached entries (overwrites cache)")
	invalidate := fs.String("invalidate", "", "verify/QA loop: clear cached translation+alignment for the "+
		"source sentences in FILE (JSON array of strings, or one per line), then exit")
	keepMatter := fs.Bool("keep-matter", false, "keep front/back matter (cover page, synopsis, credits, index)")
	skipFiles := fs.String("skip-files", "", "extra chapter title/filename patterns to skip, comma-separated (case-insensitive regex)")
	noImages := fs.Bool("no-images", false, "drop body images (no figures in the output)")
	noNotes := fs.Bool("no-notes", false, "drop footnotes entirely (markers are still stripped from prose)")
	skipCitations := fs.Bool("skip-citations", false, "leave citation-kind footnotes untranslated (saves tokens)")
	// Glossary is one extra call and keeps recurring terms consistent; it runs
	// by default — --no-glossary opts out (e.g. to reuse a pre-glossary cache,
	// whose keys carry no glossary hash). --glossary is kept as an accepted no-op.
	_ = fs.Bool("glossary", true, "(default; deprecated) build a book glossary and enforce it during translation — on unless --no-glossary")
	noGlossary := fs.Bool("no-glossary", envBool("NO_GLOSSARY", false), "skip the book glossary (also reuses caches from pre-glossary runs)")
	// The [male]/[female] tag is measured at +53 pp of gender agreement on
	// gender-critical sentences and costs ~4 tokens per tagged entry; the switch
	// exists because it rewrites the glossary block of every request.
	noGlossGender := fs.Bool("no-glossary-gender", envBool("NO_GLOSSARY_GENDER", false),
		"do not tag glossary characters with [male]/[female] (the tag makes verbs and adjectives agree with a character whose gender the source never states)")
	onlyGlossary := fs.Bool("only-glossary", false, "build (or load) the book glossary, write it to <out>.glossary.<src>-<tgt>.json, open it in your default JSON app, then exit — no translation runs; re-run normally afterward to translate using the (optionally edited) glossary, or with --force to rebuild it")
	judge := fs.Bool("judge", false, "after translating, run an independent LLM judge over every sentence; write flagged sources to <out>.flagged.json")
	judgeModel := fs.String("judge-model", envOr("JUDGE_MODEL", ""), "model for the judge pass (default: same as --model; see README before pointing it at a stronger model)")
	judgeScope := fs.String("judge-scope", envOr("JUDGE_SCOPE", "flagged"), "with --judge: flagged (default: only lexcheck-flagged + low-coverage sentences, plus a 5% calibration sample) | all (every sentence)")
	judgeInvalidate := fs.Bool("judge-invalidate", false, "with --judge: immediately clear cache for flagged sentences so the next run redoes them")
	judgeProvider := fs.String("judge-provider", envOr("JUDGE_PROVIDER", ""), "backend for the judge pass (default: --provider); needs --judge-model when it differs")
	escalateProvider := fs.String("escalate-provider", envOr("ESCALATE_PROVIDER", ""), "backend for --escalate-model (default: --provider)")
	escalateModel := fs.String("escalate-model", envOr("ESCALATE_MODEL", ""), "with --judge/--lexcheck: immediately redo flagged sentences with this stronger model (kept in the primary cache namespace)")
	// Lexcheck is free (offline) and runs by default; --no-lexcheck opts out.
	// --lexcheck is kept as an accepted no-op for backward compatibility.
	_ = fs.Bool("lexcheck", true, "(default; deprecated) static lexicon drift check — on unless --no-lexcheck")
	noLexcheck := fs.Bool("no-lexcheck", envBool("NO_LEXCHECK", false), "disable the default static lexicon drift check")
	// The wrong-language check is free and offline, and it is the only gate
	// that sees a fluent answer in the wrong language, so it gates by default;
	// --langcheck-gate=false leaves it a report (for A/B measurement).
	langcheckGate := fs.Bool("langcheck-gate", envBool("LANGCHECK_GATE", true), "re-translate wrong-language cells before lexcheck, the align gate and the judge see them (=false: report only)")

	// The proofread pass costs one more LLM call per sentence, so it is on where
	// tokens are free (gonka) and off where they are metered — see
	// translate.repairSystemPrompt for the measurement behind that split.
	// --repair / --no-repair override the per-provider default either way.
	repair := fs.Bool("repair", envBool("REPAIR", false), "proofread each translation before aligning (default: on for gonka, off otherwise)")
	noRepair := fs.Bool("no-repair", envBool("NO_REPAIR", false), "skip the proofread pass even on gonka")
	repairContext := fs.Int("context", envInt("REPAIR_CONTEXT", 0), "with the proofread pass: send the N preceding sentences and their translations as read-only context, so it can fix a wrong gender or referent instead of being forbidden to touch it (0 = off; 2 = measured best, ~3x the proofread phase; 1 is WORSE than 0 — see README)")
	typography := fs.Bool("typography", envBool("TYPOGRAPHY", true), "normalise quotation marks, dashes and punctuation spacing of ru/de/fr translations at assembly (source-mirrored quotes; letters never change); on by default, --typography=false disables")
	lexiconDir := fs.String("lexicons", envOr("LEXICON_DIR", "lexicons"), "lexicon directory for the drift check")
	alignMode := fs.String("align-mode", envOr("ALIGN_MODE", AlignHybrid),
		"alignment pass: hybrid (default: local embedding aligner + LLM fallback for gated sentences) | emb (embedding aligner only) | llm (LLM align pass)")
	embPython := fs.String("embalign-python", envOr("EMBALIGN_PYTHON", ""), "python for the embedding aligner (default: .venv-embalign/bin/python if present, else python3; see tools/embalign-setup.sh)")
	embScript := fs.String("embalign-script", envOr("EMBALIGN_SCRIPT", "tools/embalign.py"), "embedding aligner script")
	embModel := fs.String("embalign-model", envOr("EMBALIGN_MODEL", "sentence-transformers/LaBSE"), "embedding aligner encoder (HF model id)")
	embLayer := fs.Int("embalign-layer", envInt("EMBALIGN_LAYER", 8), "embedding aligner hidden layer")
	embMethod := fs.String("embalign-method", envOr("EMBALIGN_METHOD", "itermax-silent-cc"), "embedding aligner matching: argmax (precision-first, the pre-2026-09 default) | itermax (recall-first) | itermax-guarded | itermax-silent (itermax pairs only for source words argmax left unaligned) | itermax-silent-cc (the same, content words only)")
	embQ := fs.Float64("embalign-q", envFloat("EMBALIGN_Q", 0.7), "hybrid gate: alignment-coverage threshold below which the LLM align pass redoes the sentence")
	unitsFile := fs.String("units-file", envOr("EMBALIGN_UNITS_FILE", ""),
		"EXPERIMENTAL: probe JSON of known multi-word expressions whose source spans are sent to the embedding aligner (needs EMBALIGN_UNIT_GLUE in its env)")
	expressions := fs.Bool("expressions", envBool("EXPRESSIONS", false),
		"EXPERIMENTAL: tag idioms/phrasal verbs/fixed expressions in the source (one extra LLM pass per book) and tell the translate pass to render them by meaning")
	noMirror := fs.Bool("no-mirror", envBool("TRANSLATE_NO_MIRROR", false),
		"EXPERIMENTAL: drop the translate prompt's prefer-the-rendering-that-mirrors-the-source clause")
	stats := fs.String("stats", envOr("STATS_PATH", ""), "append per-request metrics (latency, status, tokens, cost) as JSONL to this file")
	progressFile := fs.String("progress-file", envOr("PROGRESS_FILE", ""), "append machine-readable NDJSON progress events (phase, done, total) to this file during conversion")
	providerSort := fs.String("provider-sort", envOr("PROVIDER_SORT", ""), "OpenRouter provider routing: throughput (fastest tokens/sec) | latency | price (empty = default routing)")
	providerOrder := fs.String("provider-order", envOr("PROVIDER_ORDER", ""), "pin OpenRouter providers by slug, comma-separated in priority order (e.g. alibaba)")
	fs.BoolVar(&verbose, "verbose", false, "verbose output")
	fs.BoolVar(&verboseSh, "v", false, "shorthand for --verbose")

	// Go's flag package stops at the first non-flag argument, so flags after the
	// positional EPUB path would be ignored. Parse repeatedly, peeling off each
	// positional, so flags and positionals may interleave freely.
	var positionals []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		positionals = append(positionals, rest[0])
		rest = rest[1:]
	}
	input := ""
	if len(positionals) > 0 {
		input = positionals[0]
	}

	cfg := &Config{
		Input:           input,
		Out:             pick(outShort, out),
		Provider:        strings.ToLower(strings.TrimSpace(*provider)),
		ClaudeBin:       envOr("CLAUDE_BIN", "claude"),
		APIKey:          os.Getenv("OPENROUTER_API_KEY"),
		BaseURL:         strings.TrimRight(envOr("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"), "/"),
		Model:           *model,
		Referer:         os.Getenv("OPENROUTER_HTTP_REFERER"),
		Title:           envOr("OPENROUTER_X_TITLE", "reader-tbook-converter"),
		ProviderSort:    *providerSort,
		ProviderOrder:   splitCodes(*providerOrder),
		Source:          pick(sourceShort, source),
		Targets:         splitCodes(pick(targetShort, target)),
		BatchSize:       *batchSize,
		AlignBatch:      *alignBatch,
		Concurrency:     *concurrency,
		MaxRetries:      *maxRetries,
		Temperature:     envFloat("TEMPERATURE", 0.3),
		Timeout:         time.Duration(envInt("REQUEST_TIMEOUT_SEC", 120)) * time.Second,
		JSONMode:        envBool("USE_JSON_MODE", true),
		CacheDir:        *cacheDir,
		LimitChapters:   *limit,
		DryRun:          *dryRun,
		Estimate:        *estimate,
		Format:          strings.ToLower(strings.TrimSpace(*format)),
		Force:           *force,
		Verbose:         verbose || verboseSh,
		KeepMatter:      *keepMatter,
		SkipFiles:       splitCodes(*skipFiles),
		NoImages:        *noImages,
		NoNotes:         *noNotes,
		SkipCitations:   *skipCitations,
		Glossary:        !*noGlossary,
		GlossaryGender:  !*noGlossGender,
		OnlyGlossary:    *onlyGlossary,
		Repair:          *repair && !*noRepair,
		RepairContext:   *repairContext,
		Judge:           *judge,
		JudgeModel:      *judgeModel,
		JudgeScope:      strings.ToLower(strings.TrimSpace(*judgeScope)),
		JudgeInvalidate: *judgeInvalidate,
		StatsPath:       *stats,
		ProgressFile:    *progressFile,
		EscalateModel:   *escalateModel,
		Lexcheck:        !*noLexcheck,
		LangcheckGate:   *langcheckGate,
		Typography:      *typography,
		LexiconDir:      *lexiconDir,
		AlignMode:       strings.ToLower(strings.TrimSpace(*alignMode)),
		EmbPython:       *embPython,
		EmbScript:       *embScript,
		EmbModel:        *embModel,
		EmbLayer:        *embLayer,
		EmbMethod:       *embMethod,
		EmbQMin:         *embQ,
		UnitsFile:       *unitsFile,
		Expressions:     *expressions,
		NoMirror:        *noMirror,
		Invalidate:      *invalidate,
	}
	cfg.JudgeProvider = normProvider(*judgeProvider)
	cfg.EscalateProvider = normProvider(*escalateProvider)
	cfg.Provider = normProvider(cfg.Provider)
	if !knownProvider(cfg.Provider) {
		return nil, fmt.Errorf("unknown --provider %q (want openrouter, gonka, claude, ollama or llamacpp)", cfg.Provider)
	}
	for _, p := range []*string{&cfg.JudgeProvider, &cfg.EscalateProvider} {
		if *p == "" {
			*p = cfg.Provider
		} else if !knownProvider(*p) {
			return nil, fmt.Errorf("unknown judge/escalate provider %q (want openrouter, gonka, claude, ollama or llamacpp)", *p)
		}
	}
	// Another backend's model namespace is unrelated to --model, so there is
	// nothing sensible to default the model to.
	if cfg.JudgeProvider != cfg.Provider && cfg.JudgeModel == "" {
		return nil, fmt.Errorf("--judge-provider %s needs --judge-model", cfg.JudgeProvider)
	}
	if cfg.EscalateProvider != cfg.Provider && cfg.EscalateModel == "" {
		return nil, fmt.Errorf("--escalate-provider %s needs --escalate-model", cfg.EscalateProvider)
	}
	// Ollama and llama-server speak the OpenAI API locally and need no key
	// (the *_API_KEY vars exist for llama-server's --api-key or a reverse
	// proxy). The OPENROUTER_* endpoint/key from .env must not leak into
	// them — nor into the Gonka gateway, which has its own key and endpoint.
	switch cfg.Provider {
	case ProviderGonka, ProviderOllama, ProviderLlamaCpp:
		cfg.BaseURL, cfg.APIKey = Endpoint(cfg.Provider)
	}
	if cfg.AlignMode != AlignLLM && cfg.AlignMode != AlignEmb && cfg.AlignMode != AlignHybrid {
		return nil, fmt.Errorf("unknown --align-mode %q (want llm, emb or hybrid)", cfg.AlignMode)
	}
	// Explicit align-mode choice (flag or env) fails hard when the local
	// aligner is missing; the built-in hybrid default degrades to llm instead.
	cfg.AlignModeExplicit = os.Getenv("ALIGN_MODE") != ""
	concurrencySet := os.Getenv("CONCURRENCY") != ""
	batchSet := os.Getenv("BATCH_SIZE") != ""
	retriesSet := os.Getenv("MAX_RETRIES") != ""
	repairSet := os.Getenv("REPAIR") != "" || os.Getenv("NO_REPAIR") != ""
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "align-mode":
			cfg.AlignModeExplicit = true
		case "concurrency":
			concurrencySet = true
		case "batch-size":
			batchSet = true
		case "max-retries":
			retriesSet = true
		case "repair", "no-repair":
			repairSet = true
		}
	})
	if cfg.Format != FormatV1 && cfg.Format != FormatV2 {
		return nil, fmt.Errorf("unknown --format %q (want v1 or v2)", cfg.Format)
	}
	if cfg.JudgeScope != JudgeScopeAll && cfg.JudgeScope != JudgeScopeFlagged {
		return nil, fmt.Errorf("unknown --judge-scope %q (want all or flagged)", cfg.JudgeScope)
	}
	// One sentence of context is measurably worse than none (80.0% vs 87.1%
	// precision on the changed sentences): it makes the proofreader confident
	// enough to touch a character's gender without the evidence to get it
	// right. Refuse it rather than ship a quieter, worse book; cmd/repair keeps
	// the knob for measuring the curve.
	if cfg.RepairContext < 0 || cfg.RepairContext == 1 {
		return nil, fmt.Errorf("--context %d is not supported (use 0 to proofread blind or 2 for neighbour context; 1 measures worse than 0)",
			cfg.RepairContext)
	}
	// The model default follows the provider, each with its own env var — the
	// MODEL in .env is an OpenRouter id and must never leak into the claude
	// CLI or an Ollama server (which would fail every call on an unknown model).
	if cfg.Model == "" {
		switch cfg.Provider {
		case ProviderGonka:
			cfg.Model = envOr("GONKA_MODEL", defaultGonkaModel)
		case ProviderClaude:
			cfg.Model = envOr("CLAUDE_MODEL", defaultClaudeModel)
		case ProviderOllama:
			cfg.Model = envOr("OLLAMA_MODEL", defaultOllamaModel)
		case ProviderLlamaCpp:
			// Empty means "adopt whatever the server serves" — llama-server
			// loads one model and ignores the requested id anyway; the run
			// resolves the real name at startup for cache keys and logs.
			cfg.Model = os.Getenv("LLAMACPP_MODEL")
		default:
			cfg.Model = envOr("MODEL", defaultOpenRouterModel)
		}
	}
	local := cfg.Provider == ProviderOllama || cfg.Provider == ProviderLlamaCpp
	// A claude CLI call carries process-startup overhead on top of generation,
	// local inference is slow outright, and Gonka's decentralized hosts serve
	// reasoning models with variable latency (MiniMax-M2 can't stop thinking);
	// give all three a roomier default timeout (explicit REQUEST_TIMEOUT_SEC
	// still wins).
	if os.Getenv("REQUEST_TIMEOUT_SEC") == "" {
		switch {
		case cfg.Provider == ProviderGonka:
			cfg.Timeout = defaultGonkaTimeout
		case cfg.Provider == ProviderClaude || local:
			cfg.Timeout = 300 * time.Second
		}
	}
	// A local server runs a few requests at once (OLLAMA_NUM_PARALLEL,
	// llama-server -np; often 1-2) and queues the rest, which then share the
	// per-request timeout budget — the default 32 would time batches out in
	// the queue. And small local models silently translate only the first few
	// items of a large batch: measured on translategemma, 16 → 1 answer,
	// 8 → all 8; 4 keeps a margin, and costs little since local generation is
	// output-bound. Explicit flag/env wins.
	if local && !concurrencySet {
		cfg.Concurrency = defaultLocalConcurrency
	}
	if local && !batchSet {
		cfg.BatchSize = defaultLocalBatch
	}
	// Gonka's decentralized hosts cap output at 16384 tokens per response
	// (reported by /models), and the global batch of 16 overflows that on
	// verbose targets (German, Spanish): whole batches come back
	// finish_reason=length and those sentences never fill. Halving the batch
	// keeps a request's output under the cap, and 8 is also the largest batch
	// that fits the gateway's 120 s router deadline on a non-reasoning model.
	// Retries, concurrency and the request timeout follow the same probe — see
	// their constants below. Explicit flag/env wins over every one of them.
	if cfg.Provider == ProviderGonka && !batchSet {
		cfg.BatchSize = defaultGonkaBatch
	}
	if cfg.Provider == ProviderGonka && !retriesSet {
		cfg.MaxRetries = defaultGonkaRetries
	}
	if cfg.Provider == ProviderGonka && !concurrencySet {
		cfg.Concurrency = defaultGonkaConcurrency
	}
	// The proofread pass is the one thing near-free tokens buy: on gonka it fixes
	// agreement, non-words and calqued expressions on ~4% of a book's sentences
	// at 87% precision for ~5 extra minutes (issue #8). Everywhere else tokens
	// are metered and gemini-class models make far fewer of those errors, so it
	// stays off. Either flag — or REPAIR/NO_REPAIR — wins over this default.
	if !repairSet && cfg.Provider == ProviderGonka {
		cfg.Repair = true
	}
	// OpenRouter ids carry a vendor prefix ("google/…"); Claude model ids never
	// do. Under the claude provider, drop such leftovers from .env rather than
	// failing every judge/escalate call on an unknown model.
	if cfg.JudgeProvider == ProviderClaude && strings.Contains(cfg.JudgeModel, "/") {
		cfg.JudgeModel = ""
	}
	if cfg.EscalateProvider == ProviderClaude && strings.Contains(cfg.EscalateModel, "/") {
		cfg.EscalateModel = ""
	}
	// Same hygiene for the local servers: Ollama ids are "name[:tag]" — a "/"
	// appears only in registry pulls ("hf.co/org/model:Q4"), which always
	// carry a ":tag" — and llama-server ignores the requested id entirely, so
	// any judge/escalate override is the served model regardless. An id with
	// "/" but no ":" is an OpenRouter leftover from .env.
	if isLocal(cfg.JudgeProvider) && strings.Contains(cfg.JudgeModel, "/") && !strings.Contains(cfg.JudgeModel, ":") {
		cfg.JudgeModel = ""
	}
	if isLocal(cfg.EscalateProvider) && strings.Contains(cfg.EscalateModel, "/") && !strings.Contains(cfg.EscalateModel, ":") {
		cfg.EscalateModel = ""
	}
	// Default judge = translate model. Measured (see README): a stronger judge
	// keeps full drift recall but flags 50-70% of sentences on style pedantry —
	// it even rejects 2/3 of its OWN escalated output — which condemns the
	// escalation loop to mass fallback. The calibrated same-model judge plus
	// lexcheck is the economical gate; --judge-model remains for audits.
	if cfg.JudgeModel == "" {
		cfg.JudgeModel = cfg.Model
	}

	// --invalidate is a cache-maintenance op; it needs no input EPUB.
	if cfg.Input == "" && cfg.Invalidate == "" {
		return nil, fmt.Errorf("missing input .epub/.tbook (usage: convert <book.epub|book.tbook> -o <book.tbook>)")
	}
	if cfg.Out == "" && cfg.Input != "" {
		// A .tbook input is the add-a-language path: default to overwriting it
		// in place (adding the new target). A book input maps to a sibling .tbook.
		if strings.HasSuffix(cfg.Input, ".tbook") {
			cfg.Out = cfg.Input
		} else {
			cfg.Out = trimBookExt(cfg.Input) + ".tbook"
		}
	}
	if len(cfg.Targets) == 0 {
		cfg.Targets = []string{"ru"}
	}
	if cfg.BatchSize < 1 {
		cfg.BatchSize = 1
	}
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	return cfg, nil
}

// Endpoint returns the base URL and API key of an OpenAI-compatible provider,
// each from its own env vars (OpenRouter for anything else).
func Endpoint(provider string) (baseURL, apiKey string) {
	switch provider {
	case ProviderGonka:
		return strings.TrimRight(envOr("GONKA_BASE_URL", "https://proxy.gonka.gg/v1"), "/"), os.Getenv("GONKA_API_KEY")
	case ProviderOllama:
		return strings.TrimRight(envOr("OLLAMA_BASE_URL", "http://localhost:11434/v1"), "/"), os.Getenv("OLLAMA_API_KEY")
	case ProviderLlamaCpp:
		return strings.TrimRight(envOr("LLAMACPP_BASE_URL", "http://localhost:8080/v1"), "/"), os.Getenv("LLAMACPP_API_KEY")
	}
	return strings.TrimRight(envOr("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"), "/"), os.Getenv("OPENROUTER_API_KEY")
}

func normProvider(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	if p == "llama.cpp" { // accept the project's own spelling
		return ProviderLlamaCpp
	}
	return p
}

func knownProvider(p string) bool {
	switch p {
	case ProviderOpenRouter, ProviderGonka, ProviderClaude, ProviderOllama, ProviderLlamaCpp:
		return true
	}
	return false
}

func isLocal(p string) bool { return p == ProviderOllama || p == ProviderLlamaCpp }

// LLM backends (mirrored in internal/translate; kept as plain strings here to
// avoid an import cycle risk — config is a leaf).
const (
	ProviderOpenRouter = "openrouter"
	ProviderGonka      = "gonka"
	ProviderClaude     = "claude"
	ProviderOllama     = "ollama"
	ProviderLlamaCpp   = "llamacpp"
)

// Alignment-pass modes (mirrored in internal/translate).
const (
	AlignLLM    = "llm"
	AlignEmb    = "emb"
	AlignHybrid = "hybrid"
)

// Output format versions.
const (
	FormatV1 = "v1"
	FormatV2 = "v2"
)

// Judge scopes.
const (
	JudgeScopeAll     = "all"     // judge every translated sentence
	JudgeScopeFlagged = "flagged" // judge lexcheck-flagged + low-coverage + calibration sample
)

// Per-provider model defaults.
const (
	defaultOpenRouterModel = "google/gemini-3.1-flash-lite"
	// Served as of 2026-09-19, and the only id on the gateway that cleared the
	// plan's bars (≥90% request success at ≥5 sent/s) in every probe cell; it
	// does not reason at all, which is why its batches fit the gateway's 120 s
	// router deadline. moonshotai/Kimi-K2.6 — the previous default, and the
	// model every gonka quality number in the reports describes — has answered
	// 404 model_not_found at every probe since 2026-09-17. Re-probe before a
	// run: the served list changed twice inside one hour of probing
	// (bench-quality/reports/gonka-models-2026-09-19.md).
	defaultGonkaModel  = "deepseek-ai/DeepSeek-V4-Flash-0731"
	defaultClaudeModel = "claude-haiku-4-5"
	defaultOllamaModel = "translategemma:12b" // Gemma 3 translation fine-tune (ollama.com/library/translategemma)
)

// defaultLocalConcurrency and defaultLocalBatch replace the global defaults
// for the local backends (ollama, llamacpp) when no flag/env sets them — a
// local server serializes past its parallel-slot count, and small local
// models drop most of a large batch (see Load). defaultGonkaBatch and
// defaultGonkaRetries do the same for gonka: its hosts cap output at 16384
// tokens (B=16 overflows on verbose targets) and its network 429s transiently
// under load, so a smaller batch and more retries make a book complete.
const (
	defaultLocalConcurrency = 2
	defaultLocalBatch       = 4
	defaultGonkaBatch       = 8
	// Three, not the eight sized for August's 429 storm: the gateway serves a
	// non-reasoning model at a p90 of 21 s for a batch of 8 today, so a request
	// that has not answered is parked, not slow, and eight consecutive waits buy
	// nothing. Three with backoff covers the transient 429 and the ~8% NDJSON
	// reply, both of which succeed on the next attempt — and they are the same
	// three attempts the target-script guard spends on a wrong-language batch.
	defaultGonkaRetries = 3
	// The gateway enforces a SHARED concurrency budget (~111 requests across all
	// its clients) and answers 429 when someone else fills it; 32 bought nothing
	// measurable against 8 and only raised that risk.
	defaultGonkaConcurrency = 8
	// The edge router cuts every upstream request at ~120 s regardless, and at a
	// p90 of 21 s anything past 60 s is a parked request cheaper to abandon and
	// retry than to wait out — measured as the difference between 0.73 and 5.72
	// sent/s end-to-end. REQUEST_TIMEOUT_SEC still wins.
	defaultGonkaTimeout = 60 * time.Second
)

// trimBookExt strips a known book extension (case-insensitive) so the default
// output lands next to the input as <name>.tbook.
func trimBookExt(path string) string {
	lower := strings.ToLower(path)
	for _, ext := range []string{".fb2.zip", ".fb2", ".epub"} {
		if strings.HasSuffix(lower, ext) {
			return path[:len(path)-len(ext)]
		}
	}
	return path
}

// pick returns the first non-empty value (used for short/long flag aliases).
func pick(short, long string) string {
	if short != "" {
		return short
	}
	return long
}

func splitCodes(s string) []string {
	var out []string
	seen := map[string]bool{}
	for c := range strings.SplitSeq(s, ",") {
		c = strings.TrimSpace(c)
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b
		}
	}
	return def
}
