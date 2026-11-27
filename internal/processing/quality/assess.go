// Package quality implements the deterministic chunk quality filter: the
// rules (Assess, no I/O) and the pipeline phase that applies them to a
// version's stored chunks.
package quality

import (
	_ "embed"
	"math"
	"strings"
	"unicode"

	"archio/internal/chunkquality"
)

// Rule ids, in the order they run and are recorded.
const (
	RuleMinChars       = "min_chars"
	RuleMinTokens      = "min_tokens"
	RuleAlphaRatio     = "alpha_ratio"
	RuleNumericOnly    = "numeric_only"
	RuleRepeated       = "repeated"
	RuleStopwordRatio  = "stopword_ratio"
	RuleOCRShortTokens = "ocr_short_tokens"
	RuleOCRMixedTokens = "ocr_mixed_tokens"
)

// cjkCharWeight is how many meaningful characters one CJK character counts
// for: a CJK sentence says in about a third of the characters what an
// alphabetic one does, so min_chars would otherwise reject real sentences.
const cjkCharWeight = 3

// minTokensForRatios is the token count below which the stopword and OCR
// ratios are not checked (too few tokens to be meaningful).
const minTokensForRatios = 5

//go:embed stopwords_en.txt
var stopwordsEN string

//go:embed stopwords_fr.txt
var stopwordsFR string

var stopwords = wordSet(stopwordsEN + "\n" + stopwordsFR)

// dateTimeWords may appear in a numeric-only chunk (dates, times, zones).
var dateTimeWords = wordSet(`am pm h min sec utc gmt
jan feb mar apr may jun jul aug sep sept oct nov dec
january february march april june july august september october november december
mon tue wed thu fri sat sun monday tuesday wednesday thursday friday saturday sunday
janv fév févr avr juil août déc
janvier février mars avril mai juin juillet septembre octobre novembre décembre
lun mer jeu ven sam dim lundi mardi mercredi jeudi vendredi samedi dimanche`)

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[strings.ToLower(w)] = true
	}
	return m
}

// Input is one chunk as docling produced it.
type Input struct {
	Text     string
	Headings []string
}

// Assessment is the verdict for one chunk and the reasons behind it.
// Reasons is never nil.
type Assessment struct {
	Verdict chunkquality.Verdict
	Reasons []chunkquality.Reason
}

// measures are the counts the rules compare.
type measures struct {
	body       string
	chars      int // letters and digits, CJK characters weighted by cjkCharWeight
	letters    int
	nonSpace   int
	tokens     []string
	meaningful int // tokens with a letter
	stop       int
	short      int // meaningful non-CJK tokens of 1-2 runes
	mixed      int // tokens mixing letters and digits
	words3     int // tokens with at least 3 letters, plus one per 2 CJK characters of a run
	hasDigit   bool
	onlyDate   bool // every meaningful token is a date/time word
}

// Assess applies the rules to all chunks of one version. The result has one
// entry per input, in order. It depends only on its arguments.
func Assess(cfg chunkquality.Config, chunks []Input) []Assessment {
	out := make([]Assessment, len(chunks))
	if !cfg.Enabled {
		for i := range out {
			out[i] = Assessment{Verdict: chunkquality.Accepted, Reasons: []chunkquality.Reason{}}
		}
		return out
	}
	ms := make([]measures, len(chunks))
	repeats := map[string]int{}
	for i, c := range chunks {
		ms[i] = measure(body(c.Text, c.Headings))
		if ms[i].chars <= cfg.RepeatMaxChars {
			repeats[normalize(ms[i].body)]++
		}
	}
	for i := range chunks {
		out[i] = judge(cfg, ms[i], repeats, len(chunks) == 1)
	}
	return out
}

func judge(cfg chunkquality.Config, m measures, repeats map[string]int, sole bool) Assessment {
	reasons := []chunkquality.Reason{}
	add := func(rule string, v chunkquality.Verdict, value, threshold float64) {
		reasons = append(reasons, chunkquality.Reason{Rule: rule, Verdict: v, Value: round4(value), Threshold: threshold})
	}
	if m.chars < cfg.MinChars {
		add(RuleMinChars, chunkquality.Rejected, float64(m.chars), float64(cfg.MinChars))
	}
	if m.meaningful < cfg.MinTokens {
		add(RuleMinTokens, chunkquality.Rejected, float64(m.meaningful), float64(cfg.MinTokens))
	}
	if m.nonSpace > 0 {
		if r := float64(m.letters) / float64(m.nonSpace); r < cfg.MinAlphaRatio {
			add(RuleAlphaRatio, chunkquality.Flagged, r, cfg.MinAlphaRatio)
		}
	}
	if cfg.RejectNumericOnly && m.hasDigit && m.onlyDate && m.chars <= cfg.NumericOnlyMaxChars {
		add(RuleNumericOnly, chunkquality.Rejected, float64(m.chars), float64(cfg.NumericOnlyMaxChars))
	}
	if cfg.RepeatMin > 0 && m.chars <= cfg.RepeatMaxChars {
		if n := repeats[normalize(m.body)]; n >= cfg.RepeatMin {
			add(RuleRepeated, chunkquality.Rejected, float64(n), float64(cfg.RepeatMin))
		}
	}
	if len(m.tokens) >= minTokensForRatios {
		if r := float64(m.stop) / float64(len(m.tokens)); r > cfg.MaxStopwordRatio {
			add(RuleStopwordRatio, chunkquality.Flagged, r, cfg.MaxStopwordRatio)
		}
		if m.meaningful > 0 {
			if r := float64(m.short) / float64(m.meaningful); r > cfg.MaxShortTokenRatio {
				add(RuleOCRShortTokens, chunkquality.Flagged, r, cfg.MaxShortTokenRatio)
			}
		}
		if r := float64(m.mixed) / float64(len(m.tokens)); r > cfg.MaxMixedTokenRatio {
			add(RuleOCRMixedTokens, chunkquality.Flagged, r, cfg.MaxMixedTokenRatio)
		}
	}
	if sole && soleChunkKept(cfg, m, reasons) {
		for i := range reasons {
			reasons[i].Verdict = chunkquality.Flagged
		}
	}
	verdict := chunkquality.Accepted
	for _, r := range reasons {
		if r.Verdict == chunkquality.Rejected {
			verdict = chunkquality.Rejected
			break
		}
		verdict = chunkquality.Flagged
	}
	return Assessment{Verdict: verdict, Reasons: reasons}
}

// soleChunkKept reports whether a version's only chunk, rejected only for
// being short, has enough real words to be flagged instead.
func soleChunkKept(cfg chunkquality.Config, m measures, reasons []chunkquality.Reason) bool {
	if cfg.SoleChunkMinWords <= 0 || m.words3 < cfg.SoleChunkMinWords {
		return false
	}
	rejected := false
	for _, r := range reasons {
		switch r.Rule {
		case RuleMinChars, RuleMinTokens:
			rejected = true
		case RuleOCRShortTokens, RuleOCRMixedTokens, RuleNumericOnly, RuleRepeated:
			return false
		}
	}
	return rejected
}

// body drops the leading lines that repeat the chunk's headings, in order.
func body(text string, headings []string) string {
	lines := strings.Split(text, "\n")
	i := 0
	for _, h := range headings {
		if i < len(lines) && strings.TrimSpace(lines[i]) == strings.TrimSpace(h) {
			i++
			continue
		}
		break
	}
	return strings.Join(lines[i:], "\n")
}

func measure(b string) measures {
	m := measures{body: b, onlyDate: true}
	run := 0 // length of the current run of CJK characters
	for _, r := range b {
		if !unicode.IsSpace(r) {
			m.nonSpace++
		}
		if isCJK(r) {
			run++
		} else {
			m.words3 += run / 2
			run = 0
		}
		switch {
		case isCJK(r):
			m.letters++
			m.chars += cjkCharWeight
		case unicode.IsLetter(r):
			m.letters++
			m.chars++
		case unicode.IsDigit(r):
			m.chars++
			m.hasDigit = true
		}
	}
	m.words3 += run / 2
	m.tokens = tokenize(b)
	for _, t := range m.tokens {
		letters, digits, cjk := 0, 0, false
		for _, r := range t {
			switch {
			case unicode.IsLetter(r):
				letters++
				cjk = cjk || isCJK(r)
			case unicode.IsDigit(r):
				digits++
			}
		}
		if stopwords[t] {
			m.stop++
		}
		if letters > 0 && digits > 0 {
			m.mixed++
		}
		if letters >= 3 && !cjk {
			m.words3++
		}
		if letters == 0 {
			continue
		}
		m.meaningful++
		if !cjk && len([]rune(t)) <= 2 {
			m.short++
		}
		if !dateTimeWords[strings.Trim(t, "'-")] {
			m.onlyDate = false
		}
	}
	return m
}

// tokenize lowercases b and splits it on anything but letters, digits, '
// and -. Each CJK rune is a token of its own (those scripts have no spaces).
func tokenize(b string) []string {
	b = strings.ToLower(strings.ReplaceAll(b, "’", "'"))
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range b {
		switch {
		case isCJK(r):
			flush()
			out = append(out, string(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'' || r == '-':
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return out
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// normalize is the repetition key: lowercase, digit runs as 0, whitespace
// collapsed.
func normalize(b string) string {
	var sb strings.Builder
	prevDigit := false
	for _, r := range strings.ToLower(b) {
		if unicode.IsDigit(r) {
			if !prevDigit {
				sb.WriteByte('0')
			}
			prevDigit = true
			continue
		}
		prevDigit = false
		sb.WriteRune(r)
	}
	return strings.Join(strings.Fields(sb.String()), " ")
}

func round4(v float64) float64 { return math.Round(v*1e4) / 1e4 }
