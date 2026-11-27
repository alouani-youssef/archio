package textindex

import (
	"math"
	"testing"
)

func TestBM25_KnownValue(t *testing.T) {
	s := Stats{Chunks: 2, Terms: 10, DF: map[string]int{"meeting": 1}}
	d := Doc{Len: 5, TF: map[string]int{"meeting": 1}}
	want := math.Log(1+(2-1+0.5)/1.5) * (1 * 2.2) / (1 + 1.2*(0.25+0.75*5.0/5.0))
	if got := BM25(s, []string{"meeting"}, d); math.Abs(got-want) > 1e-9 {
		t.Fatalf("BM25 = %v, want %v", got, want)
	}
}

func TestBM25_TermInEveryChunkNonNegative(t *testing.T) {
	s := Stats{Chunks: 3, Terms: 9, DF: map[string]int{"x": 3}}
	got := BM25(s, []string{"x"}, Doc{Len: 3, TF: map[string]int{"x": 1}})
	if math.IsNaN(got) || got < 0 {
		t.Fatalf("BM25 = %v, want >= 0", got)
	}
}

func TestBM25_EmptyStats(t *testing.T) {
	if got := BM25(Stats{}, []string{"x"}, Doc{Len: 1, TF: map[string]int{"x": 1}}); got != 0 {
		t.Fatalf("BM25 = %v, want 0", got)
	}
}

func TestBM25_LongerDocScoresLower(t *testing.T) {
	s := Stats{Chunks: 10, Terms: 200, DF: map[string]int{"x": 2}}
	short := BM25(s, []string{"x"}, Doc{Len: 5, TF: map[string]int{"x": 1}})
	long := BM25(s, []string{"x"}, Doc{Len: 50, TF: map[string]int{"x": 1}})
	if !(short > long) {
		t.Fatalf("short %v, long %v: want short > long", short, long)
	}
}
