package search

import (
	"bytes"
	"sort"

	"archio/internal/textindex"
)

// candidate is one hit of the vector pool with its lexical document.
type candidate struct {
	hit Hit
	doc textindex.Doc
}

// rerank scores every candidate with BM25 for the query terms, normalises
// the lexical scores by the pool's maximum, fuses them with the cosine score
// (rerankScore = (1-w)·cosine + w·lexical) and returns the hits sorted by it
// (ties: cosine desc, version id, position), ranked from 1. It does not
// truncate.
func rerank(cands []candidate, s textindex.Stats, query []string, w float64) []Hit {
	lex := make([]float64, len(cands))
	var top float64
	for i, c := range cands {
		lex[i] = textindex.BM25(s, query, c.doc)
		top = max(top, lex[i])
	}
	hits := make([]Hit, len(cands))
	for i, c := range cands {
		h := c.hit
		if top > 0 {
			h.LexicalScore = lex[i] / top
		}
		h.RerankScore = (1-w)*h.Score + w*h.LexicalScore
		hits[i] = h
	}
	sort.SliceStable(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		switch {
		case a.RerankScore != b.RerankScore:
			return a.RerankScore > b.RerankScore
		case a.Score != b.Score:
			return a.Score > b.Score
		case a.VersionID != b.VersionID:
			return bytes.Compare(a.VersionID[:], b.VersionID[:]) < 0
		}
		return a.ChunkPosition < b.ChunkPosition
	})
	for i := range hits {
		hits[i].Rank = i + 1
	}
	return hits
}
