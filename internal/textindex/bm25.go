package textindex

import "math"

// BM25 parameters: term-frequency saturation and length normalisation.
const (
	K1 = 1.2
	B  = 0.75
)

// Stats are a bucket's corpus counts: searchable chunks, their total term
// count, and the document frequency of the terms loaded.
type Stats struct {
	Chunks int
	Terms  int64
	DF     map[string]int
}

// Doc is one chunk's length (terms, with repeats) and term frequencies.
type Doc struct {
	Len int
	TF  map[string]int
}

// BM25 scores d for the (deduplicated) query terms against s. It is 0 for an
// empty corpus and never negative.
func BM25(s Stats, query []string, d Doc) float64 {
	if s.Chunks == 0 {
		return 0
	}
	avgdl := float64(s.Terms) / float64(s.Chunks)
	norm := 1 - B
	if avgdl > 0 {
		norm += B * float64(d.Len) / avgdl
	}
	n := float64(s.Chunks)
	var score float64
	for _, t := range query {
		tf := float64(d.TF[t])
		if tf == 0 {
			continue
		}
		df := float64(min(s.DF[t], s.Chunks))
		idf := math.Log(1 + (n-df+0.5)/(df+0.5))
		score += idf * tf * (K1 + 1) / (tf + K1*norm)
	}
	return score
}
