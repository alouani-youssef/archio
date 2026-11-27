package textindex

import (
	"reflect"
	"testing"
)

func TestTerms_Basic(t *testing.T) {
	got := Terms("Please wait until a meeting host brings you into the call")
	want := []string{"please", "wait", "meeting", "host", "brings", "call"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Terms = %q, want %q", got, want)
	}
}

func TestTerms_NFDMatchesNFC(t *testing.T) {
	nfd, nfc := Terms("réunion"), Terms("réunion")
	if !reflect.DeepEqual(nfd, nfc) || !reflect.DeepEqual(nfc, []string{"réunion"}) {
		t.Fatalf("NFD %q, NFC %q, want both [réunion]", nfd, nfc)
	}
}

func TestTerms_SplitsElisionAndHyphen(t *testing.T) {
	want := []string{"agenda", "réunion", "bilan"}
	for _, in := range []string{"l'agenda réunion-bilan", "l’agenda réunion-bilan"} {
		if got := Terms(in); !reflect.DeepEqual(got, want) {
			t.Errorf("Terms(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTerms_DropsShortAndLongNumbers(t *testing.T) {
	if got := Terms("a 7 2024 1234567890123"); !reflect.DeepEqual(got, []string{"2024"}) {
		t.Fatalf("Terms = %q, want [2024]", got)
	}
}

func TestTerms_CJKRunesKept(t *testing.T) {
	if got := Terms("会议"); !reflect.DeepEqual(got, []string{"会", "议"}) {
		t.Fatalf("Terms = %q, want [会 议]", got)
	}
}

func TestTerms_StopwordOnly(t *testing.T) {
	got := Terms("the and le la")
	if got == nil || len(got) != 0 {
		t.Fatalf("Terms = %#v, want empty non-nil", got)
	}
}

func TestCount(t *testing.T) {
	if got := Count([]string{"a", "b", "a"}); !reflect.DeepEqual(got, map[string]int{"a": 2, "b": 1}) {
		t.Fatalf("Count = %v", got)
	}
}
