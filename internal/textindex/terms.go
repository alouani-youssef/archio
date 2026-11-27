// Package textindex holds the lexical index behind search re-ranking: the
// tokenizer, the BM25 scorer and the incremental term counts.
package textindex

import (
	_ "embed"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

//go:embed stopwords_en.txt
var stopwordsEN string

//go:embed stopwords_fr.txt
var stopwordsFR string

// Stopwords is the lower-cased English and French stopword set, shared with
// the quality rules.
var Stopwords = wordSet(stopwordsEN + "\n" + stopwordsFR)

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[strings.ToLower(w)] = true
	}
	return m
}

// maxDigits is the longest all-digit term kept (longer runs are ids, not words).
const maxDigits = 12

// Terms returns the index terms of text in order, with repeats: NFC, lower
// case, split on anything but letters and digits, each CJK rune a term of its
// own; stopwords, one-rune terms and digit runs longer than maxDigits dropped.
func Terms(text string) []string {
	text = strings.ToLower(norm.NFC.String(text))
	out := []string{}
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		w := cur.String()
		cur.Reset()
		if utf8.RuneCountInString(w) < 2 || Stopwords[w] || (allDigits(w) && utf8.RuneCountInString(w) > maxDigits) {
			return
		}
		out = append(out, w)
	}
	for _, r := range text {
		switch {
		case isCJK(r):
			flush()
			out = append(out, string(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r):
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return out
}

// Count returns the frequency of each term.
func Count(terms []string) map[string]int {
	m := make(map[string]int, len(terms))
	for _, t := range terms {
		m[t]++
	}
	return m
}

func allDigits(w string) bool {
	for _, r := range w {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}
