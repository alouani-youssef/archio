package quality

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"archio/internal/chunkquality"
)

// paragraph is a long, plain sentence that passes every rule.
var paragraph = strings.Repeat("Archio stores every upload as an immutable version and converts documents into searchable passages. ", 2)

func rules(a Assessment) []string {
	out := []string{}
	for _, r := range a.Reasons {
		out = append(out, r.Rule)
	}
	return out
}

func assessOne(t *testing.T, cfg chunkquality.Config, text string, headings ...string) Assessment {
	t.Helper()
	return Assess(cfg, []Input{{Text: text, Headings: headings}})[0]
}

func TestAssess_ShortOCRFragmentRejected(t *testing.T) {
	a := assessOne(t, chunkquality.DefaultConfig(), "Ö i")
	want := []chunkquality.Reason{
		{Rule: RuleMinChars, Verdict: chunkquality.Rejected, Value: 2, Threshold: 30},
		{Rule: RuleMinTokens, Verdict: chunkquality.Rejected, Value: 2, Threshold: 5},
	}
	if a.Verdict != chunkquality.Rejected || !reflect.DeepEqual(a.Reasons, want) {
		t.Fatalf("got %+v", a)
	}
}

func TestAssess_SoleShortCaptionFlagged(t *testing.T) {
	a := assessOne(t, chunkquality.DefaultConfig(), "A Software Factory Circa 2022")
	want := []chunkquality.Reason{
		{Rule: RuleMinChars, Verdict: chunkquality.Flagged, Value: 25, Threshold: 30},
		{Rule: RuleMinTokens, Verdict: chunkquality.Flagged, Value: 4, Threshold: 5},
	}
	if a.Verdict != chunkquality.Flagged || !reflect.DeepEqual(a.Reasons, want) {
		t.Fatalf("got %+v", a)
	}
}

func TestAssess_CaptionWithOtherChunksRejected(t *testing.T) {
	out := Assess(chunkquality.DefaultConfig(), []Input{{Text: "A Software Factory Circa 2022"}, {Text: paragraph}})
	if out[0].Verdict != chunkquality.Rejected || out[1].Verdict != chunkquality.Accepted {
		t.Fatalf("got %+v", out)
	}
}

func TestAssess_SoleChunkExceptionOff(t *testing.T) {
	cfg := chunkquality.DefaultConfig()
	cfg.SoleChunkMinWords = 0
	if a := assessOne(t, cfg, "A Software Factory Circa 2022"); a.Verdict != chunkquality.Rejected {
		t.Fatalf("got %+v", a)
	}
}

func TestAssess_NumericOnly(t *testing.T) {
	for _, text := range []string{"2024-01-05", "10:45 AM", "12 / 03 / 2024", "lundi 5 mars 2024"} {
		a := assessOne(t, chunkquality.DefaultConfig(), text)
		if a.Verdict != chunkquality.Rejected || !contains(rules(a), RuleNumericOnly) {
			t.Errorf("%q: got %+v", text, a)
		}
	}
	if a := assessOne(t, chunkquality.DefaultConfig(), "5 apples"); contains(rules(a), RuleNumericOnly) {
		t.Errorf("5 apples: got %+v", a)
	}
}

func TestAssess_NumberTableOnlyFlagged(t *testing.T) {
	table := strings.Repeat("Jan 2024 | 1,234 | 5,678 | 12.5%\n", 6)
	a := assessOne(t, chunkquality.DefaultConfig(), table)
	if a.Verdict != chunkquality.Flagged || !reflect.DeepEqual(rules(a), []string{RuleAlphaRatio}) {
		t.Fatalf("got %+v", a)
	}
}

func TestAssess_RepeatedFooters(t *testing.T) {
	in := []Input{{Text: "Page 3 of 12"}, {Text: paragraph}, {Text: "Page 4 of 12"}, {Text: paragraph + " More."}, {Text: "Page 5 of 12"}}
	out := Assess(chunkquality.DefaultConfig(), in)
	for _, i := range []int{0, 2, 4} {
		if out[i].Verdict != chunkquality.Rejected || !reflect.DeepEqual(rules(out[i]), []string{RuleMinChars, RuleMinTokens, RuleRepeated}) {
			t.Fatalf("chunk %d: got %+v", i, out[i])
		}
		if r := out[i].Reasons[2]; r.Value != 3 || r.Threshold != 3 {
			t.Fatalf("chunk %d repeated reason: %+v", i, r)
		}
	}
	for _, i := range []int{1, 3} {
		if out[i].Verdict != chunkquality.Accepted {
			t.Fatalf("chunk %d: got %+v", i, out[i])
		}
	}
}

func TestAssess_TwoFootersNotRepeated(t *testing.T) {
	out := Assess(chunkquality.DefaultConfig(), []Input{{Text: "Page 3 of 12"}, {Text: "Page 4 of 12"}, {Text: paragraph}})
	if contains(rules(out[0]), RuleRepeated) {
		t.Fatalf("got %+v", out[0])
	}
}

func TestAssess_LongRepeatedParagraphKept(t *testing.T) {
	long := strings.Repeat("Signed agreements are archived for ten years by the records office. ", 4)
	out := Assess(chunkquality.DefaultConfig(), []Input{{Text: long}, {Text: long}, {Text: long}})
	for i, a := range out {
		if a.Verdict != chunkquality.Accepted {
			t.Fatalf("chunk %d: got %+v", i, a)
		}
	}
}

func TestAssess_StopwordHeavyFlagged(t *testing.T) {
	for _, text := range []string{
		"there were those which would have been with them before this report",
		"nous avons été avec elles pendant toute cette semaine",
	} {
		a := assessOne(t, chunkquality.DefaultConfig(), text)
		if a.Verdict != chunkquality.Flagged || !reflect.DeepEqual(rules(a), []string{RuleStopwordRatio}) {
			t.Errorf("%q: got %+v", text, a)
		}
	}
}

func TestAssess_OCRShortTokensFlagged(t *testing.T) {
	a := assessOne(t, chunkquality.DefaultConfig(), "T h e  q u a r t e r l y  r e p o r t  w a s  f i n e  t o d a y")
	if a.Verdict != chunkquality.Flagged || !contains(rules(a), RuleOCRShortTokens) {
		t.Fatalf("got %+v", a)
	}
}

func TestAssess_OCRMixedTokensFlagged(t *testing.T) {
	a := assessOne(t, chunkquality.DefaultConfig(), "c0nt3nt w1th m4ny d1g1ts in th3 w0rds here")
	if a.Verdict != chunkquality.Flagged || !reflect.DeepEqual(rules(a), []string{RuleOCRMixedTokens}) {
		t.Fatalf("got %+v", a)
	}
}

func TestAssess_HeadingStripped(t *testing.T) {
	text := "Introduction to the quarterly report\nSee below"
	// A second chunk keeps the sole-chunk exception out of the way.
	out := Assess(chunkquality.DefaultConfig(), []Input{{Text: text, Headings: []string{"Introduction to the quarterly report"}}, {Text: paragraph}})
	if out[0].Verdict != chunkquality.Rejected {
		t.Fatalf("matching heading: got %+v", out[0])
	}
	if a := assessOne(t, chunkquality.DefaultConfig(), text, "Other"); a.Verdict != chunkquality.Accepted {
		t.Fatalf("non-matching heading: got %+v", a)
	}
}

func TestAssess_DisabledAcceptsEverything(t *testing.T) {
	cfg := chunkquality.DefaultConfig()
	cfg.Enabled = false
	for _, a := range Assess(cfg, []Input{{Text: "Ö i"}, {Text: "2024-01-05"}}) {
		if a.Verdict != chunkquality.Accepted || a.Reasons == nil || len(a.Reasons) != 0 {
			t.Fatalf("got %+v", a)
		}
	}
}

func TestAssess_RulesTurnedOff(t *testing.T) {
	cfg := chunkquality.DefaultConfig()
	cfg.MinChars, cfg.MinTokens, cfg.MinAlphaRatio, cfg.RejectNumericOnly, cfg.RepeatMin = 0, 0, 0, false, 0
	cfg.MaxStopwordRatio, cfg.MaxShortTokenRatio, cfg.MaxMixedTokenRatio = 1, 1, 1
	in := []Input{{Text: "Ö i"}, {Text: "2024-01-05"}, {Text: "Page 3 of 12"}, {Text: "Page 4 of 12"}, {Text: "Page 5 of 12"},
		{Text: "c0nt3nt w1th m4ny d1g1ts in th3 w0rds here"}, {Text: strings.Repeat("Jan 2024 | 1,234\n", 6)}}
	for i, a := range Assess(cfg, in) {
		if a.Verdict != chunkquality.Accepted {
			t.Fatalf("chunk %d: got %+v", i, a)
		}
	}
}

func TestAssess_CJKCountsRunes(t *testing.T) {
	a := assessOne(t, chunkquality.DefaultConfig(), "今天下午三点在会议室开会讨论项目进度以及下个季度的预算安排和人员调整计划")
	if a.Verdict != chunkquality.Accepted {
		t.Fatalf("got %+v", a)
	}
}

func TestAssess_Deterministic(t *testing.T) {
	in := []Input{{Text: "Ö i"}, {Text: paragraph}, {Text: "Page 3 of 12"}, {Text: "2024-01-05"},
		{Text: "there were those which would have been with them before this report"}}
	first := Assess(chunkquality.DefaultConfig(), in)
	if !reflect.DeepEqual(first, Assess(chunkquality.DefaultConfig(), in)) {
		t.Fatal("two runs differ")
	}
	r := rand.New(rand.NewSource(1))
	for range 10 {
		shuffled := append([]Input{in[0]}, in[1:]...)
		r.Shuffle(len(shuffled)-1, func(i, j int) { shuffled[i+1], shuffled[j+1] = shuffled[j+1], shuffled[i+1] })
		if got := Assess(chunkquality.DefaultConfig(), shuffled)[0]; !reflect.DeepEqual(got, first[0]) {
			t.Fatalf("shuffle changed verdict: %+v", got)
		}
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestAssess_ShortCJKSentenceAccepted(t *testing.T) {
	out := Assess(chunkquality.DefaultConfig(), []Input{{Text: "请等待会议主持人让您进入通话"}, {Text: paragraph}})
	if out[0].Verdict != chunkquality.Accepted {
		t.Fatalf("got %+v", out[0])
	}
}

func TestAssess_SoleShortCJKCaptionFlagged(t *testing.T) {
	if a := assessOne(t, chunkquality.DefaultConfig(), "软件工厂"); a.Verdict != chunkquality.Flagged {
		t.Fatalf("got %+v", a)
	}
	// A single CJK character is still junk.
	if a := assessOne(t, chunkquality.DefaultConfig(), "目"); a.Verdict != chunkquality.Rejected {
		t.Fatalf("got %+v", a)
	}
}
