package translate

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dimando/reader/converter/internal/align"
	"github.com/dimando/reader/converter/internal/cache"
	"github.com/dimando/reader/converter/internal/embalign"
	"github.com/dimando/reader/converter/internal/jsonx"
	"github.com/dimando/reader/converter/internal/langcheck"
	"github.com/dimando/reader/converter/internal/lexcheck"
	"github.com/dimando/reader/converter/internal/progress"
	"github.com/dimando/reader/converter/internal/segment"
	"github.com/dimando/reader/converter/internal/stopwords"
	"github.com/dimando/reader/converter/internal/tbook"
	"github.com/schollz/progressbar/v3"
	"golang.org/x/sync/errgroup"
)

// maxRounds is the total number of translation passes per language: the first
// pass plus retries for sentences the model dropped (returned no chunks for).
// Transient HTTP failures are already retried inside Client.Translate.
const maxRounds = 3

// Alignment-pass modes. AlignEmb and AlignHybrid use the local embedding
// aligner (internal/embalign) instead of — or, for hybrid, in front of — the
// LLM align pass.
const (
	AlignLLM    = "llm"    // LLM align pass only (production default)
	AlignEmb    = "emb"    // embedding aligner only; no LLM fallback
	AlignHybrid = "hybrid" // embedding aligner, LLM pass for gated sentences
)

// DefaultEmbQMin is the hybrid-gate coverage threshold: an embedding
// alignment covering less than this fraction of the translation's CONTENT
// words (all words when the target has no stopword list) goes to the LLM
// align pass instead. Content-word coverage, because function words —
// articles, clitics, copulas — routinely and harmlessly ship unaligned and
// their noise drowns the gate's real signal, an unaligned content word.
// Measured on an en→ru novel, 0.7 over all words routed ~7% of sentences to
// the LLM (together with the lexcheck part of the gate).
const DefaultEmbQMin = 0.7

// WordAligner is the embedding aligner interface (satisfied by
// *embalign.Aligner): word strings in, [srcWordIdx, tgtWordIdx] pairs out.
type WordAligner interface {
	Align(srcWords, tgtWords []string) ([][2]int, error)
}

// BatchWordAligner is the optional batched fast path (satisfied by
// *embalign.Aligner): many sentence pairs per request, encoded by the child in
// one padded forward pass per side — ~2x faster than per-sentence on CPU. A
// nil per-item result marks that item's failure (gated like a low-Q alignment).
type BatchWordAligner interface {
	AlignBatch(srcs, tgts [][]string) ([][][2]int, error)
}

// UnitBatchWordAligner is the EXPERIMENTAL unit-aware batched path (satisfied
// by *embalign.Aligner): the same request plus per-sentence expression spans
// (source word ranges [start, end)) for the child's unit-glue step. Used only
// when Pipeline.Units is set; without it the plain BatchWordAligner path runs.
type UnitBatchWordAligner interface {
	AlignBatchUnits(srcs, tgts [][]string, units [][][2]int) ([][][2]int, error)
}

// UnitWordAligner is the per-sentence twin of UnitBatchWordAligner, for the
// fallback path (non-batch aligner, or a child that rejected the batch line).
type UnitWordAligner interface {
	AlignUnits(srcWords, tgtWords []string, units [][2]int) ([][2]int, error)
}

// embBatchSize is the embedding-aligner request size. The child encodes each
// request in length-sorted padded sub-batches of 32; a large request gives the
// sort enough spread to group similar lengths (measured ~1.9x over unsorted on
// real book sentences).
const embBatchSize = 256

// Pipeline translates sentences into the cache via OpenRouter.
type Pipeline struct {
	Client      *Client
	CacheDir    string
	Source      string
	BatchSize   int
	AlignBatch  int // align-pass batch size; 0 = max(1, BatchSize/4). Smaller batches measurably reduce positional drift.
	Concurrency int
	Force       bool // re-translate even cached sentences (overwrites cache)

	// Glossary, when non-empty, is appended to every translate prompt as
	// enforced terminology. CacheModel then carries a glossary-hash suffix so
	// glossary translations never mix with plain ones in the cache.
	Glossary   []GlossEntry
	CacheModel string // cache-key model component; empty = Client model

	// Repair runs the proofread pass (1.5) between translate and align: the
	// align pass then consumes the proofread text, and the final cache entry is
	// namespaced with RepairCacheModel so it never answers for an unrepaired
	// run. Default-on for gonka only — see repairSystemPrompt for what it fixes
	// and why it is off where tokens are metered.
	Repair bool

	// RepairContext (--context N) sends the N preceding sentences with their
	// translations along with each proofread item, so the pass can settle what
	// one sentence cannot (a character's gender, a pronoun's referent) instead
	// of being forbidden to touch it. Costs ~3x the phase's wall time; 0 = off,
	// and 1 is measured worse than off — see repairSystemPrompt.
	RepairContext int

	// prevOf supplies the read-only neighbour context of one sentence for the
	// current target. Built per target before the repair phase (a cache read
	// per sentence) and read-only while the concurrent batches run; nil when
	// RepairContext is 0.
	prevOf func(s *tbook.Sentence) []prevItem

	// Embedding alignment (see AlignLLM/AlignEmb/AlignHybrid). EmbAligner must
	// be non-nil for the emb/hybrid modes. LexDicts, when non-nil, supplies the
	// per-target lexcheck dictionary for the hybrid gate (nil dict = Q-only
	// gate). EmbQMin is the gate's coverage threshold (0 = DefaultEmbQMin).
	AlignMode  string
	EmbAligner WordAligner
	LexDicts   func(target string) *lexcheck.Dict
	EmbQMin    float64

	// Units is EXPERIMENTAL (research-only, nil in production): a lookup from a
	// source sentence and its word spans to the spans of known multi-word
	// expressions in it, as source word ranges [start, end). When non-nil and
	// the aligner is unit-aware, they ride along with each align request so the
	// child can glue every word of an expression onto the target group the
	// expression rendered as (see embalign.LoadUnitsFile and the
	// EMBALIGN_UNIT_GLUE gate in tools/embalign.py).
	Units func(src string, words [][2]int) [][2]int

	// Progress, when non-nil, receives machine-readable NDJSON progress
	// events (--progress-file) alongside the human bars.
	Progress *progress.Sink

	// LangNudge puts the target-script guard's reminder in the prompt from the
	// FIRST attempt, not only after a wrong-language reply. Set by the langcheck
	// gate when it re-translates cells that already came back in the wrong
	// language once: the gonka gateway answers an identical request from cache,
	// so an unchanged prompt would buy the same wrong answer.
	LangNudge bool

	// Expressions (--expressions) runs the source-side expression pass before
	// translating and hands each sentence's tags to the translate prompt.
	// NoMirror (--no-mirror) drops the translate prompt's mirror-the-source
	// clause. Both change the translation, so the caller must namespace the
	// cache with TranslateVariant.
	Expressions bool
	NoMirror    bool
	exprOf      map[string][]Expr // src → tags; set by prepareExpressions

	mu          sync.Mutex
	lastErr     error // most recent batch failure, for the leftovers warning
	totalSents  int
	cachedSents int
	okSents     int
	leftSents   int
	errSents    int
	progTarget  string // current target language, for progress events
	progTotal   int    // current phase's item count, for progress events
	// wrongLang counts, per target, the sentences the target-script guard
	// refused to cache, with one verbatim example.
	wrongLang map[string]*wrongLangNote
}

func (p *Pipeline) updateBarDescription(bar *progressbar.ProgressBar, name string) {
	if bar == nil {
		return
	}
	p.mu.Lock()
	width := len(strconv.Itoa(p.totalSents))
	if width < 1 {
		width = 1
	}
	format := fmt.Sprintf("%%-9s [ok:%%%dd/%%d | left:%%%dd | err:%%%dd]", width, width, width)
	desc := fmt.Sprintf(format, name, p.okSents, p.totalSents, p.leftSents, p.errSents)
	p.mu.Unlock()
	bar.Describe(desc)
}

func (p *Pipeline) addBatchResult(bar *progressbar.ProgressBar, name string, failed, succeeded int) {
	p.mu.Lock()
	p.okSents += succeeded
	p.leftSents -= (failed + succeeded)
	p.errSents += failed
	target, done, total := p.progTarget, p.progTotal-p.leftSents, p.progTotal
	p.mu.Unlock()
	p.updateBarDescription(bar, name)
	p.Progress.Update(name, target, done, total)
}

// noteErr records a batch failure so the "sentences left" warning can say why.
func (p *Pipeline) noteErr(err error) {
	p.mu.Lock()
	p.lastErr = err
	p.mu.Unlock()
}

// rawModel is the cache-key model component of the RAW translation: the model
// id plus any glossary hash, WITHOUT the repair marker. cacheModel adds the
// marker for the final aligned entry, whose text differs between a repaired and
// an unrepaired run and must therefore never be shared between them.
func (p *Pipeline) rawModel() string {
	if p.CacheModel != "" {
		return p.CacheModel
	}
	return p.Client.Model()
}

// cacheModel is the namespace of the FINAL aligned entry.
func (p *Pipeline) cacheModel() string {
	if p.Repair {
		return RepairCacheModel(p.rawModel(), p.RepairContext)
	}
	return p.rawModel()
}

// repairModel is the namespace of the PROOFREAD TEXT. It is the raw model
// component (the raw translation is the same with and without proofreading, so
// toggling repair never re-translates) plus a context marker: proofread with
// the neighbouring sentences visible is a different text from proofread
// blind, and the two must never answer for each other.
func (p *Pipeline) repairModel() string {
	return RepairTextCacheModel(p.rawModel(), p.RepairContext)
}

// RepairCacheModel marks a cache-key model component as produced with the
// proofread pass on. Only the FINAL aligned entry carries it: an alignment of
// proofread text must never answer for an unrepaired run, while the raw
// translation the proofreader consumes is the same either way. ctxN carries
// through so a context-repaired book's alignments stay in their own namespace.
func RepairCacheModel(model string, ctxN int) string {
	return model + "+rp" + ctxSuffix(ctxN)
}

// RepairTextCacheModel is the model component of the proofread TEXT (see
// Pipeline.repairModel); pass the raw model component and the run's --context.
func RepairTextCacheModel(rawModel string, ctxN int) string {
	return rawModel + ctxSuffix(ctxN)
}

func ctxSuffix(ctxN int) string {
	if ctxN <= 0 {
		return ""
	}
	return ":c" + strconv.Itoa(ctxN)
}

// CacheKeyModel returns the cache-key model component for a model and an
// optional glossary hash (empty hash = plain model).
func CacheKeyModel(model, glossaryHash string) string {
	model = BaseModel(model)
	if glossaryHash == "" {
		return model
	}
	return model + "+g:" + glossaryHash
}

type item struct {
	key string
	s   *tbook.Sentence
}

// translateInput / repairInput / alignInput are one sentence as sent to the
// model, per phase.
// (No character offsets: the model echoes numbered source-word text; offsets
// are computed locally by align.BuildTextAlign.)
type translateInput struct {
	ID   string `json:"id"`
	Src  string `json:"src"`
	Expr []Expr `json:"expr,omitempty"` // --expressions tags, when the sentence has any
}

// repairInput carries the existing translation for the proofreader to fix,
// plus (with --context) the preceding sentences as read-only context.
type repairInput struct {
	ID   string     `json:"id"`
	Src  string     `json:"src"`
	Tr   string     `json:"tr"`
	Prev []prevItem `json:"prev,omitempty"`
}

// prevItem is a neighbouring sentence with its translation, sent read-only.
// The translation is the RAW pass-1 text, not the proofread one: batches run
// concurrently, so a neighbour's proofread text may or may not exist yet, and
// a context that depends on scheduling would make the run unreproducible.
type prevItem struct {
	Src string `json:"src"`
	Tr  string `json:"tr"`
}

type alignInput struct {
	ID    string `json:"id"`
	Src   string `json:"src"`
	Words string `json:"words"` // numbered source words: "0:Los 1:hábitos …"
	Tr    string `json:"tr"`
}

// numberedWords renders a sentence's tokenized words as the numbered list the
// v5 align prompt expects.
func numberedWords(s *tbook.Sentence) string {
	runes := []rune(s.Src)
	var sb strings.Builder
	for i, w := range s.Words {
		a, b := w[0], w[1]
		if a < 0 || b > len(runes) || a >= b {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(strconv.Itoa(i))
		sb.WriteByte(':')
		sb.WriteString(string(runes[a:b]))
	}
	return sb.String()
}

// suspiciousTranslation reports model-output artifacts that must never reach
// the book: leaked special tokens (<bos>, <eos>, <|…|>, …) or the Unicode
// replacement character. Such a translation is dropped and retried.
var artifactRE = regexp.MustCompile(`(?i)<(bos|eos|pad|unk|s|/s|im_start|im_end)>|<\|[a-z_]+\|>|\x{FFFD}`)

func suspiciousTranslation(text string) bool {
	return artifactRE.MatchString(text)
}

// phase is one of the two production passes.
type phase int

const (
	phaseTranslate phase = iota
	phaseRepair
	phaseAlign
)

func (ph phase) String() string {
	switch ph {
	case phaseTranslate:
		return "translate"
	case phaseRepair:
		return "repair"
	default:
		return "align"
	}
}

// textKey is the cache key holding the text a phase produces or consumes: the
// proofread text when repair is on, the raw pass-1 translation otherwise. Both
// live in the RAW model namespace, so toggling repair never re-translates.
func (p *Pipeline) textKey(src, target string) string {
	if p.Repair {
		return cache.RepairKey(src, p.Source, target, p.repairModel())
	}
	return cache.TrKey(src, p.Source, target, p.rawModel())
}

// Run translates every target language (hub-and-spoke: each target is
// translated from the source independently). Already-cached sentences are
// skipped, so the run is resumable and adding a language only does the new one.
func (p *Pipeline) Run(ctx context.Context, sentences []*tbook.Sentence, targets []string) error {
	if p.Expressions && p.exprOf == nil {
		if _, err := p.prepareExpressions(ctx, sentences); err != nil {
			return err
		}
	}
	for _, target := range targets {
		if err := p.runTarget(ctx, sentences, target); err != nil {
			return err
		}
	}
	return nil
}

// runTarget produces one target in TWO passes: translate everything pending,
// then align everything translated-but-unaligned. Decoupling avoids the
// positional drift a single translate+align pass falls into at batch scale.
func (p *Pipeline) runTarget(ctx context.Context, sentences []*tbook.Sentence, target string) error {
	needTr, needRp, needAl, nUnique, cached := p.pendingTwoPhase(sentences, target, p.Force)
	if p.Repair {
		fmt.Printf("[%s] %d unique sentences — %d cached, %d to translate, %d to proofread, %d to align\n",
			target, nUnique, cached, len(needTr), len(needRp), len(needAl))
	} else {
		fmt.Printf("[%s] %d unique sentences — %d cached, %d to translate, %d to align\n",
			target, nUnique, cached, len(needTr), len(needAl))
	}

	p.mu.Lock()
	p.totalSents = nUnique
	p.cachedSents = cached
	p.mu.Unlock()

	if len(needTr) > 0 {
		sys := translateSystemPromptOpts(LangName(p.Source), LangName(target), p.Glossary,
			TrOpts{Expressions: p.Expressions, NoMirror: p.NoMirror})
		t0 := time.Now()
		if err := p.runPhase(ctx, sys, needTr, target, phaseTranslate); err != nil {
			return err
		}
		el := time.Since(t0)
		fmt.Printf("[%s] translate phase: %d sentences in %s (%.1f sent/s)\n",
			target, len(needTr), el.Round(time.Second), float64(len(needTr))/el.Seconds())
	}
	// Sentences just translated are now alignable. Force must NOT propagate
	// here: force means "redo, don't trust the cache" — but the raw translation
	// was just rewritten, and keeping force on would put every sentence back in
	// the translate set and skip the align phase entirely (escalated sentences
	// then ship with no alignment at all).
	// Pass 1.5: proofread the raw translations, so the align pass locates
	// fragments inside the text that actually ships. Recomputed after the
	// translate phase, which just produced more proofreadable sentences.
	if p.Repair {
		if _, needRp, _, _, _ = p.pendingTwoPhase(sentences, target, false); len(needRp) > 0 {
			p.prevOf = p.buildPrevContext(sentences, target)
			defer func() { p.prevOf = nil }() // never outlive this target
			sys := repairSystemPrompt(LangName(p.Source), LangName(target), p.Glossary, p.RepairContext)
			t0 := time.Now()
			if err := p.runPhase(ctx, sys, needRp, target, phaseRepair); err != nil {
				return err
			}
			el := time.Since(t0)
			fmt.Printf("[%s] proofread phase: %d sentences in %s (%.1f sent/s)\n",
				target, len(needRp), el.Round(time.Second), float64(len(needRp))/el.Seconds())
			// A sentence the proofreader never returned (dropped id, or batches
			// that failed all rounds) keeps its raw translation as its proofread
			// text: shipping it unproofread is right, and freezing that decision
			// keeps the align phase and every later run consistent.
			frozen, refused := p.freezeUnrepaired(needRp, target)
			if frozen > 0 {
				fmt.Printf("[%s] %d sentences kept their unproofread text\n", target, frozen)
			}
			if len(refused) > 0 {
				fmt.Printf("[%s] %d sentences dropped their wrong-language raw text instead of freezing it\n",
					target, len(refused))
				p.noteWrongLang(target, refused, "", phaseRepair)
			}
		}
	}
	if _, _, needAl, _, _ = p.pendingTwoPhase(sentences, target, false); len(needAl) > 0 {
		if p.EmbAligner != nil && (p.AlignMode == AlignEmb || p.AlignMode == AlignHybrid) {
			needAl = p.embedAlign(ctx, needAl, target)
		}
		if len(needAl) > 0 {
			sys := alignSystemPrompt(LangName(p.Source), LangName(target))
			t0 := time.Now()
			if err := p.runPhase(ctx, sys, needAl, target, phaseAlign); err != nil {
				return err
			}
			el := time.Since(t0)
			fmt.Printf("[%s] LLM align phase: %d sentences in %s (%.1f sent/s)\n",
				target, len(needAl), el.Round(time.Second), float64(len(needAl))/el.Seconds())
		}
	}
	p.reportWrongLang(target)
	return nil
}

// embedAlign aligns pending sentences with the local embedding aligner,
// writing final cache entries indistinguishable from LLM-aligned ones (same
// key, same shape — FillFromCache, judge and escalation are agnostic). In
// hybrid mode, sentences the gate rejects (lexcheck flag or coverage below
// EmbQMin) are returned for the LLM align pass; in emb mode nothing is
// returned and gate-rejected sentences ship as aligned-by-embedding anyway.
func (p *Pipeline) embedAlign(ctx context.Context, items []item, target string) (leftover []item) {
	var dict *lexcheck.Dict
	if p.LexDicts != nil {
		dict = p.LexDicts(target)
	}
	stop := stopwords.Set(target)
	bar := progressbar.Default(int64(len(items)), "embalign")
	aligned, gated, done := 0, 0, 0
	step := func() { // one item processed: human bar + machine progress
		_ = bar.Add(1)
		done++
		p.Progress.Update("embalign", target, done, len(items))
	}
	t0 := time.Now()

	type prep struct {
		it      item
		text    string
		trWords [][2]int
	}
	batcher, canBatch := p.EmbAligner.(BatchWordAligner)
	dead := false
	next := 0 // first item not yet processed (for the dead-aligner tail)

	for start := 0; start < len(items) && !dead && ctx.Err() == nil; start += embBatchSize {
		end := min(start+embBatchSize, len(items))
		next = end
		preps := make([]prep, 0, end-start)
		for _, it := range items[start:end] {
			raw, ok := cache.Read(p.CacheDir, p.textKey(it.s.Src, target))
			if !ok || strings.TrimSpace(raw.Text) == "" {
				step()
				continue // no raw translation to align; ships via the raw fallback
			}
			text := ensureListPrefix(it.s.Src, raw.Text)
			preps = append(preps, prep{it: it, text: text, trWords: segment.Tokenize(text)})
		}
		if len(preps) == 0 {
			continue
		}
		srcs := make([][]string, len(preps))
		tgts := make([][]string, len(preps))
		var units [][][2]int // EXPERIMENTAL: nil unless p.Units is set
		if p.Units != nil {
			units = make([][][2]int, len(preps))
		}
		for i, pr := range preps {
			srcs[i] = embalign.WordStrings(pr.it.s.Src, pr.it.s.Words)
			tgts[i] = embalign.WordStrings(pr.text, pr.trWords)
			if units != nil {
				units[i] = p.Units(pr.it.s.Src, pr.it.s.Words)
			}
		}

		// Batched fast path; per-sentence fallback covers non-batch aligners and
		// a child that rejects the batch protocol (old script). A nil per-item
		// result — failure or death mid-chunk — gates that sentence.
		var results [][][2]int
		if canBatch {
			var res [][][2]int
			var err error
			// EXPERIMENTAL unit-aware call when spans are available and the
			// aligner understands them; otherwise the production call verbatim.
			if ub, ok := batcher.(UnitBatchWordAligner); ok && units != nil {
				res, err = ub.AlignBatchUnits(srcs, tgts, units)
			} else {
				res, err = batcher.AlignBatch(srcs, tgts)
			}
			switch {
			case err == nil:
				results = res
			case errors.Is(err, embalign.ErrDead):
				dead = true
			default:
				canBatch = false // protocol failure: stop batching, go per-sentence
			}
		}
		if results == nil && !dead {
			results = make([][][2]int, len(preps))
			single, unitCapable := p.EmbAligner.(UnitWordAligner)
			for i := range preps {
				var pairs [][2]int
				var err error
				if unitCapable && units != nil {
					pairs, err = single.AlignUnits(srcs[i], tgts[i], units[i])
				} else {
					pairs, err = p.EmbAligner.Align(srcs[i], tgts[i])
				}
				if err != nil {
					if errors.Is(err, embalign.ErrDead) {
						dead = true
						break
					}
					continue // per-sentence failure: results[i] stays nil → gated
				}
				if pairs == nil {
					pairs = [][2]int{}
				}
				results[i] = pairs
			}
		}

		for i, pr := range preps {
			var pairs [][2]int
			if results != nil {
				pairs = results[i]
			}
			if pairs == nil { // failed or unprocessed: gate like a low-Q alignment
				if p.AlignMode == AlignHybrid {
					leftover = append(leftover, pr.it)
					gated++
				}
				step()
				continue
			}
			chunks, q := embalign.Chunks(pairs, pr.trWords)
			tr := tbook.Translation{Text: pr.text, Align: chunks, Q: q}
			qGate := embalign.ContentQ(chunks, pr.trWords, pr.text, stop)
			if p.AlignMode == AlignHybrid && p.rejectEmbedded(dict, pr.it.s, tr, qGate, target) {
				leftover = append(leftover, pr.it)
				gated++
				step()
				continue
			}
			_ = cache.Write(p.CacheDir, pr.it.key, tr)
			aligned++
			step()
		}
	}
	if dead && next < len(items) {
		fmt.Printf("[%s] embedding aligner died — %d sentences fall back to the LLM align pass\n",
			target, len(items)-next)
		if p.AlignMode == AlignHybrid {
			leftover = append(leftover, items[next:]...)
		}
	}
	_ = bar.Finish()
	p.Progress.Final("embalign", target, done, len(items))
	el := time.Since(t0)
	fmt.Printf("[%s] embedding-aligned %d sentences locally; %d gated to the LLM align pass (%s, %.1f sent/s)\n",
		target, aligned, gated, el.Round(time.Second), float64(len(items))/el.Seconds())
	return leftover
}

// rejectEmbedded is the hybrid gate: too-low alignment coverage (q is the
// content-word score from embalign.ContentQ), or a lexcheck flag
// (drift/wrong-word evidence), sends the sentence to the LLM align pass
// instead.
func (p *Pipeline) rejectEmbedded(dict *lexcheck.Dict, s *tbook.Sentence, tr tbook.Translation, q float64, target string) bool {
	qmin := p.EmbQMin
	if qmin == 0 {
		qmin = DefaultEmbQMin
	}
	if q < qmin {
		return true
	}
	if dict != nil {
		tmp := &tbook.Sentence{Src: s.Src, Words: s.Words, Tr: map[string]tbook.Translation{target: tr}}
		if dict.CheckSentence(tmp, target).Flagged {
			return true
		}
	}
	return false
}

// pendingTwoPhase splits not-yet-final sentences (de-duped) into the translate
// set (no raw translation cached), the repair set (translated, not yet
// proofread — empty unless Repair is on) and the align set (text ready, not
// aligned). With force, every sentence goes to the translate set regardless of
// cache.
func (p *Pipeline) pendingTwoPhase(sentences []*tbook.Sentence, target string, force bool) (needTr, needRp, needAl []item, nUnique, cached int) {
	model, raw := p.cacheModel(), p.rawModel()
	seen := map[string]bool{}
	for _, s := range sentences {
		key := cache.Key(s.Src, p.Source, target, model)
		if seen[key] {
			continue
		}
		seen[key] = true
		if !force {
			if fin, ok := cache.Read(p.CacheDir, key); ok {
				if suspiciousTranslation(fin.Text) {
					cache.Remove(p.CacheDir, key) // heal: artifact slipped into an earlier align
				} else {
					cached++
					continue
				}
			}
			trKey := cache.TrKey(s.Src, p.Source, target, raw)
			if tr, ok := cache.Read(p.CacheDir, trKey); ok {
				if suspiciousTranslation(tr.Text) {
					// A leaked-token artifact slipped into an earlier run's raw
					// translation — drop it and re-translate.
					cache.Remove(p.CacheDir, trKey)
				} else {
					// Alignable once the text the align pass will consume exists:
					// the proofread text with repair on, the raw one without.
					if p.Repair {
						if _, ok := cache.Read(p.CacheDir, p.textKey(s.Src, target)); !ok {
							needRp = append(needRp, item{key: key, s: s})
							continue
						}
					}
					needAl = append(needAl, item{key: key, s: s})
					continue
				}
			}
		}
		needTr = append(needTr, item{key: key, s: s})
	}
	return needTr, needRp, needAl, len(seen), cached
}

// doneKey is the cache entry whose existence means a phase finished a sentence:
// the raw translation for translate, the proofread text for repair, the final
// aligned entry for align.
func (p *Pipeline) doneKey(it item, target string, ph phase) string {
	switch ph {
	case phaseTranslate:
		return cache.TrKey(it.s.Src, p.Source, target, p.rawModel())
	case phaseRepair:
		return cache.RepairKey(it.s.Src, p.Source, target, p.repairModel())
	default:
		return it.key
	}
}

// freezeUnrepaired copies the raw translation into the proofread namespace for
// every sentence the repair phase did not produce, and returns how many. Without
// it those sentences would have no text for the align pass and would be retried
// as pending on every later run, forever.
//
// It freezes a DECISION, so it must never freeze a wrong-language raw
// translation: that text would then be proofread by definition and no later run
// would retry it (the same shape as the 1118 sentences a 429 storm once froze
// unproofread). A raw translation the target-script guard would have refused is
// left unfrozen instead, and the sentence ships untranslated.
func (p *Pipeline) freezeUnrepaired(items []item, target string) (frozen int, refused []string) {
	raw, rp := p.rawModel(), p.repairModel()
	guard := p.langGuardOn(target)
	for _, it := range items {
		rpKey := cache.RepairKey(it.s.Src, p.Source, target, rp)
		if _, ok := cache.Read(p.CacheDir, rpKey); ok {
			continue
		}
		tr, ok := cache.Read(p.CacheDir, cache.TrKey(it.s.Src, p.Source, target, raw))
		if !ok || strings.TrimSpace(tr.Text) == "" {
			continue // never translated either; the raw fallback reports it
		}
		if guard {
			if wrong, _ := langcheck.WrongScript(it.s.Src, tr.Text, p.Source, target); wrong {
				cache.Remove(p.CacheDir, cache.TrKey(it.s.Src, p.Source, target, raw))
				refused = append(refused, it.s.Src)
				continue
			}
		}
		if err := cache.Write(p.CacheDir, rpKey, tr); err == nil {
			frozen++
		}
	}
	return frozen, refused
}

// buildPrevContext returns the neighbour-context lookup for one target: for a
// sentence, the RepairContext sentences before it IN BOOK ORDER with their raw
// translations (a neighbour with no translation is skipped — a source-only
// neighbour settles nothing). Nil when the run proofreads blind, which is what
// the context-free prompt is written for. Costs one cache read per sentence,
// once per target, against a phase that spends minutes in the model.
func (p *Pipeline) buildPrevContext(sentences []*tbook.Sentence, target string) func(*tbook.Sentence) []prevItem {
	if p.RepairContext <= 0 {
		return nil
	}
	raw := p.rawModel()
	prev := make([]prevItem, len(sentences))
	// Repeated sentences share one item in the pending sets (deduped by cache
	// key, keeping the first occurrence) — so index by that same first one.
	idx := make(map[*tbook.Sentence]int, len(sentences))
	for i, s := range sentences {
		if _, dup := idx[s]; !dup {
			idx[s] = i
		}
		tr, _ := cache.Read(p.CacheDir, cache.TrKey(s.Src, p.Source, target, raw))
		prev[i] = prevItem{Src: s.Src, Tr: strings.TrimSpace(tr.Text)}
	}
	return func(s *tbook.Sentence) []prevItem {
		i, ok := idx[s]
		if !ok || i == 0 {
			return nil
		}
		out := make([]prevItem, 0, p.RepairContext)
		for j := max(0, i-p.RepairContext); j < i; j++ {
			if prev[j].Tr == "" {
				continue
			}
			out = append(out, prev[j])
		}
		return out
	}
}

// runPhase runs one phase's batches with the dropped-sentence retry loop. A
// sentence is "done" for the translate phase when its raw translation is cached,
// for the align phase when its final alignment is cached.
func (p *Pipeline) runPhase(ctx context.Context, system string, items []item, target string, ph phase) error {
	remaining := items
	p.mu.Lock()
	p.progTarget, p.progTotal = target, len(items)
	p.mu.Unlock()
	// The phase's closing progress line is guaranteed even when retries leave
	// sentences behind (done < total then; the leftovers warning explains why).
	defer func() { p.Progress.Final(ph.String(), target, len(items)-len(remaining), len(items)) }()
	// A batch phase reports nothing until its batch returns, possibly hours
	// later: open it with a line so the wait has a phase and a total to show.
	if p.Client.Batched() {
		p.Progress.Update(ph.String(), target, 0, len(items))
	}
	for round := 0; round < maxRounds && len(remaining) > 0; round++ {
		p.mu.Lock()
		p.leftSents = len(remaining)
		p.errSents = 0
		p.okSents = p.totalSents - len(remaining)
		p.mu.Unlock()

		if round > 0 {
			fmt.Printf("[%s] retrying %d sentences (%s, round %d/%d)\n",
				target, len(remaining), ph, round+1, maxRounds)
		}
		if err := p.phaseBatches(ctx, system, remaining, target, ph); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var still []item
		for _, it := range remaining {
			if _, ok := cache.Read(p.CacheDir, p.doneKey(it, target, ph)); !ok {
				still = append(still, it)
			}
		}
		remaining = still
	}
	if len(remaining) > 0 {
		why := ""
		p.mu.Lock()
		if p.lastErr != nil {
			why = fmt.Sprintf(" (last error: %v)", p.lastErr)
		}
		p.mu.Unlock()
		fmt.Printf("[%s] WARNING: %d sentences left at phase %s%s\n", target, len(remaining), ph, why)
	}
	return nil
}

// batchSizeFor returns the batch size for a phase: alignment runs in smaller
// batches (attention over many long alignment items is where cheap models
// drift), translation in full ones.
func (p *Pipeline) batchSizeFor(ph phase) int {
	if ph == phaseAlign {
		if p.AlignBatch > 0 {
			return p.AlignBatch
		}
		return max(1, p.BatchSize/4)
	}
	return p.BatchSize
}

// phaseBatches splits items into batches and runs them concurrently. Batch
// failures are left for the next round — except a subscription usage limit,
// which cancels the remaining batches and aborts the run (waiting out a
// multi-hour window inside the process helps nobody; the cache resumes).
func (p *Pipeline) phaseBatches(ctx context.Context, system string, items []item, target string, ph phase) error {
	size := p.batchSizeFor(ph)
	var batches [][]item
	for i := 0; i < len(items); i += size {
		end := min(i+size, len(items))
		batches = append(batches, items[i:end])
	}

	bar := progressbar.Default(int64(len(batches)), ph.String())
	p.updateBarDescription(bar, ph.String())
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(p.Client.Workers(p.Concurrency))
	for _, batch := range batches {
		batch := batch
		g.Go(func() error {
			err := p.doBatch(ctx, system, batch, target, ph, bar)
			_ = bar.Add(1)
			return err
		})
	}
	err := g.Wait()
	_ = bar.Finish()
	return err
}

// doBatch runs one batch. Its returned error is non-nil ONLY for failures that
// must abort the run (usage limit) — ordinary batch failures return nil and
// are retried by the round loop.
//
// Items are sent under short per-batch ids ("1".."n"), never the 64-hex cache
// keys: a cheap model reliably echoes short ids where long ones get mangled or
// dropped (the judge learned this first), and ids are echoed in BOTH request
// and reply — at batch 16 the hex keys alone were ~30% of translate tokens.
func (p *Pipeline) doBatch(ctx context.Context, system string, batch []item, target string, ph phase, bar *progressbar.ProgressBar) error {
	ctx = WithPhase(ctx, ph.String())
	// Progress-bar statistics: a sentence counts as done when its phase's cache
	// entry exists (the same check the round loop uses).
	defer func() {
		successCount := 0
		for _, it := range batch {
			if _, ok := cache.Read(p.CacheDir, p.doneKey(it, target, ph)); ok {
				successCount++
			}
		}
		failCount := len(batch) - successCount
		p.addBatchResult(bar, ph.String(), failCount, successCount)
	}()

	// byID resolves an echoed short id back to the batch item.
	byID := func(id string) (item, bool) {
		n, err := strconv.Atoi(strings.TrimSpace(id))
		if err != nil || n < 1 || n > len(batch) {
			return item{}, false
		}
		return batch[n-1], true
	}

	// The text phases (translate, repair) run behind the target-script guard:
	// a batch whose reply is not in the target language is re-queued with a
	// nudge instead of being cached (see langguard.go).
	if ph == phaseTranslate || ph == phaseRepair {
		return p.textPhaseBatch(ctx, system, batch, target, ph, byID)
	}

	// align phase
	inputs := make([]alignInput, len(batch))
	for i, it := range batch {
		tr, _ := cache.Read(p.CacheDir, p.textKey(it.s.Src, target))
		inputs[i] = alignInput{ID: strconv.Itoa(i + 1), Src: it.s.Src, Words: numberedWords(it.s),
			Tr: ensureListPrefix(it.s.Src, tr.Text)}
	}
	userJSON, err := jsonx.Marshal(inputs)
	if err != nil {
		return nil
	}
	out, err := p.Client.Translate(ctx, system, string(userJSON))
	if err != nil {
		p.noteErr(err)
		return abortOnly(err)
	}
	for id, chunks := range out {
		it, ok := byID(id)
		if !ok {
			continue
		}
		// The raw translation is the canonical text; the align output only
		// locates fragments inside it. An echo that diverged from the raw text
		// (unlocatable mapped fragment) returns the zero Translation — retried
		// next round; a sentence that never aligns still ships via the
		// raw-translation fallback in FillFromCache.
		n, _ := strconv.Atoi(strings.TrimSpace(id))
		tr := align.BuildTextAlign(chunks, it.s.Src, it.s.Words, inputs[n-1].Tr)
		if tr.Text == "" {
			continue
		}
		_ = cache.Write(p.CacheDir, it.key, tr)
	}
	return nil
}

// abortOnly keeps only the errors that must abort the whole run: a
// subscription usage limit, or a permanent CLI failure (bad model, logged
// out) that would fail every remaining batch identically. Anything else is an
// ordinary batch failure the round loop retries, reported as nil.
func abortOnly(err error) error {
	if _, ok := errors.AsType[*UsageLimitError](err); ok {
		return err
	}
	if _, ok := errors.AsType[*ModelNotFoundError](err); ok {
		return err // a 404 fails every remaining batch identically
	}
	if ce, ok := errors.AsType[*cliError](err); ok && ce.perm {
		return err
	}
	if ae, ok := errors.AsType[*apiError](err); ok && ae.fatal {
		return err // a rejected or failed batch: the next one fails the same way
	}
	return nil
}

// listPrefixRE matches a leading list marker ("1. ", "12) ") in a source
// sentence.
var listPrefixRE = regexp.MustCompile(`^(\d{1,3}[.)])\s+`)

// ensureListPrefix restores a source sentence's leading list marker when the
// model dropped it from the translation — deterministic, so it is applied at
// raw-translation read time rather than cached.
func ensureListPrefix(src, text string) string {
	m := listPrefixRE.FindStringSubmatch(src)
	if m == nil || text == "" {
		return text
	}
	digits := strings.TrimRight(m[1], ".)")
	if strings.HasPrefix(text, digits) {
		return text
	}
	return m[1] + " " + text
}

// CountPending returns how many unique (sentence,target) translations are not
// yet cached — i.e. how much work needs the API. Zero means a fully offline
// assemble/resume is possible (no key required). When force is set every unique
// pair counts as pending, since cached entries will be re-translated.
func CountPending(sentences []*tbook.Sentence, targets []string, cacheDir, source, model string, force bool) int {
	seen := map[string]bool{}
	pending := 0
	for _, target := range targets {
		for _, s := range sentences {
			key := cache.Key(s.Src, source, target, model)
			if seen[key] {
				continue
			}
			seen[key] = true
			if force {
				pending++
				continue
			}
			if fin, ok := cache.Read(cacheDir, key); !ok || suspiciousTranslation(fin.Text) {
				pending++ // absent, or carries an artifact that healing will redo
			}
		}
	}
	return pending
}

// CountPendingTranslate returns how many unique (sentence,target) pairs have
// no cached RAW translation — the work that strictly needs the LLM. With
// align-mode emb the align phase is local, so a run whose translate phase is
// clean (e.g. re-aligning after a PromptVersion bump) needs no API at all.
func CountPendingTranslate(sentences []*tbook.Sentence, targets []string, cacheDir, source, model string, force bool) int {
	seen := map[string]bool{}
	pending := 0
	for _, target := range targets {
		for _, s := range sentences {
			key := cache.TrKey(s.Src, source, target, model)
			if seen[key] {
				continue
			}
			seen[key] = true
			if force {
				pending++
				continue
			}
			if tr, ok := cache.Read(cacheDir, key); !ok || suspiciousTranslation(tr.Text) {
				pending++
			}
		}
	}
	return pending
}

// CountPendingRepair returns how many unique (sentence,target) pairs have no
// cached PROOFREAD text yet — the work the pass 1.5 (--repair) still owes. The
// model component is the proofread-TEXT namespace (RepairTextCacheModel); an
// empty one means the run does not proofread, so nothing is pending.
func CountPendingRepair(sentences []*tbook.Sentence, targets []string, cacheDir, source, model string, force bool) int {
	if model == "" {
		return 0
	}
	seen := map[string]bool{}
	pending := 0
	for _, target := range targets {
		for _, s := range sentences {
			key := cache.RepairKey(s.Src, source, target, model)
			if seen[key] {
				continue
			}
			seen[key] = true
			if force {
				pending++
				continue
			}
			if rp, ok := cache.Read(cacheDir, key); !ok || suspiciousTranslation(rp.Text) {
				pending++
			}
		}
	}
	return pending
}

// FillFromCache populates each sentence's tr[target] from the cache. A sentence
// with no final aligned entry falls back to its raw pass-1 translation with an
// empty alignment (translated, no highlights) — better than shipping it
// untranslated; sentences with neither get an empty translation. Returns the
// count of (sentence,target) pairs found and missing.
// The final entry lives under finalModel (which carries the repair marker when
// the run proofreads); the raw translation lives under rawModel and the
// proofread text under repairModel (empty when the run does not proofread), so
// the fallback finds the text the book would have shipped either way.
func FillFromCache(sentences []*tbook.Sentence, targets []string, cacheDir, source, finalModel,
	rawModel, repairModel string) (found, missing int) {
	textKey := func(src, target string) string {
		if repairModel != "" {
			return cache.RepairKey(src, source, target, repairModel)
		}
		return cache.TrKey(src, source, target, rawModel)
	}
	for _, s := range sentences {
		for _, target := range targets {
			key := cache.Key(s.Src, source, target, finalModel)
			if tr, ok := cache.Read(cacheDir, key); ok && !suspiciousTranslation(tr.Text) {
				s.Tr[target] = tr
				found++
				continue
			}
			if raw, ok := cache.Read(cacheDir, textKey(s.Src, target)); ok &&
				raw.Text != "" && !suspiciousTranslation(raw.Text) {
				s.Tr[target] = tbook.Translation{Text: ensureListPrefix(s.Src, raw.Text), Align: []tbook.AlignChunk{}}
				found++
				continue
			}
			s.Tr[target] = tbook.Translation{Text: "", Align: []tbook.AlignChunk{}}
			missing++
		}
	}
	return found, missing
}
