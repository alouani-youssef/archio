package search

import (
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"

	apperr "archio/pkg/errors"
)

func TestSearchParams_Valid(t *testing.T) {
	v, err := url.ParseQuery("q=+lease+terms+&contentType=Application/PDF&contentType=text/plain" +
		"&meta.numberOfPages.gte=2&meta.wordCount.lte=5000.5&meta.name.in=a,+b&meta.encodingFormat.eq=application/pdf" +
		"&limit=5&allVersions=1&groupBy=version")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseParams(v, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := Params{
		Query:        "lease terms",
		ContentTypes: []string{"application/pdf", "text/plain"},
		Meta: []MetaFilter{
			{Prop: "encodingFormat", Op: "eq", Values: []string{"application/pdf"}},
			{Prop: "name", Op: "in", Values: []string{"a", "b"}},
			{Prop: "numberOfPages", Op: "gte", Values: []string{"2"}},
			{Prop: "wordCount", Op: "lte", Values: []string{"5000.5"}},
		},
		Limit:       5,
		AllVersions: true,
		GroupBy:     "version",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestSearchParams_Defaults(t *testing.T) {
	got, err := ParseParams(url.Values{"q": {"x"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := Params{Query: "x", Limit: 10, GroupBy: "chunk"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
	for _, b := range []string{"true", "1"} {
		if p, err := ParseParams(url.Values{"q": {"x"}, "allVersions": {b}}, 0); err != nil || !p.AllVersions {
			t.Fatalf("allVersions=%s: %+v %v", b, p, err)
		}
	}
	for _, b := range []string{"false", "0"} {
		if p, err := ParseParams(url.Values{"q": {"x"}, "allVersions": {b}}, 0); err != nil || p.AllVersions {
			t.Fatalf("allVersions=%s: %+v %v", b, p, err)
		}
	}
	if p, err := ParseParams(url.Values{"q": {"x"}, "meta.numberOfPages.in": {"1, 2.5"}}, 0); err != nil ||
		!reflect.DeepEqual(p.Meta, []MetaFilter{{Prop: "numberOfPages", Op: "in", Values: []string{"1", "2.5"}}}) {
		t.Fatalf("numeric in: %+v %v", p, err)
	}
}

func TestSearchParams_Invalid(t *testing.T) {
	cases := map[string]string{
		"missing q":            "limit=5",
		"blank q":              "q=+++",
		"repeated q":           "q=a&q=b",
		"limit 0":              "q=x&limit=0",
		"limit 51":             "q=x&limit=51",
		"limit nan":            "q=x&limit=ten",
		"groupBy x":            "q=x&groupBy=x",
		"allVersions yes":      "q=x&allVersions=yes",
		"unknown prop":         "q=x&meta.color.eq=red",
		"gte on string":        "q=x&meta.name.gte=a",
		"lte on string":        "q=x&meta.encodingFormat.lte=a",
		"gte not a number":     "q=x&meta.numberOfPages.gte=abc",
		"eq numeric not num":   "q=x&meta.wordCount.eq=abc",
		"in numeric not num":   "q=x&meta.wordCount.in=1,abc",
		"in empty entry":       "q=x&meta.name.in=a,,b",
		"in trailing comma":    "q=x&meta.name.in=a,",
		"eq empty":             "q=x&meta.name.eq=",
		"unknown op":           "q=x&meta.name.like=a",
		"meta too short":       "q=x&meta.name=a",
		"meta too long":        "q=x&meta.name.eq.x=a",
		"meta repeated":        "q=x&meta.name.eq=a&meta.name.eq=b",
		"nan number":           "q=x&meta.wordCount.gte=NaN",
		"inf number":           "q=x&meta.wordCount.gte=Inf",
		"hex number":           "q=x&meta.wordCount.gte=0x10",
		"underscore number":    "q=x&meta.wordCount.gte=1_000",
		"huge exponent":        "q=x&meta.wordCount.gte=1e999999",
		"empty contentType":    "q=x&contentType=+",
		"unknown param":        "q=x&foo=1",
		"case-sensitive param": "Q=x",
	}
	for name, raw := range cases {
		v, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ParseParams(v, 0)
		var ae *apperr.Error
		if !errors.As(err, &ae) || ae.Status != 400 || ae.Code != "invalid_search" {
			t.Errorf("%s (%s): got %v, want 400 invalid_search", name, raw, err)
		}
	}
}

// Values PostgreSQL would reject (numeric range, NUL bytes, invalid UTF-8)
// must fail validation instead of failing the query.
func TestSearchParams_RejectsValuesPostgresCannotTake(t *testing.T) {
	cases := map[string]url.Values{
		"underflowing exponent": {"q": {"x"}, "meta.wordCount.gte": {"1e-20000"}},
		"overflowing exponent":  {"q": {"x"}, "meta.wordCount.lte": {"1e400"}},
		"tiny number":           {"q": {"x"}, "meta.wordCount.gte": {"1e-301"}},
		"40-digit number":       {"q": {"x"}, "meta.numberOfPages.eq": {strings.Repeat("1234567890", 4)}},
		"zero huge exponent":    {"q": {"x"}, "meta.numberOfPages.in": {"1,0e99999"}},
		"NUL in q":              {"q": {"a\x00b"}},
		"invalid UTF-8 q":       {"q": {"a\xffb"}},
		"invalid UTF-8 type":    {"q": {"x"}, "contentType": {"text/\xff"}},
		"NUL in type":           {"q": {"x"}, "contentType": {"text/\x00"}},
		"NUL in meta":           {"q": {"x"}, "meta.name.eq": {"a\x00"}},
		"invalid UTF-8 meta":    {"q": {"x"}, "meta.encodingFormat.in": {"a,\xfe"}},
		"NUL in limit":          {"q": {"x"}, "limit": {"5\x00"}},
		"NUL in key":            {"q": {"x"}, "meta.name\x00.eq": {"a"}},
	}
	for name, v := range cases {
		_, err := ParseParams(v, 0)
		var ae *apperr.Error
		if !errors.As(err, &ae) || ae.Status != 400 || ae.Code != "invalid_search" {
			t.Errorf("%s: got %v, want 400 invalid_search", name, err)
		}
	}
	for _, ok := range []string{"0", "0.000", "-0", "1e-299", "1e299", "12345678901234567890123456789012"} {
		if _, err := ParseParams(url.Values{"q": {"x"}, "meta.wordCount.gte": {ok}}, 0); err != nil {
			t.Errorf("%s rejected: %v", ok, err)
		}
	}
}

func TestSearchParams_QueryLength(t *testing.T) {
	if _, err := ParseParams(url.Values{"q": {strings.Repeat("é", 1000)}}, 0); err != nil {
		t.Fatalf("1000 runes rejected: %v", err)
	}
	if _, err := ParseParams(url.Values{"q": {strings.Repeat("é", 1001)}}, 0); err == nil {
		t.Fatal("1001 runes accepted")
	}
	if _, err := ParseParams(url.Values{"q": {"  " + strings.Repeat("a", 1000) + "  "}}, 0); err != nil {
		t.Fatalf("length must be counted after trimming: %v", err)
	}
}

func TestSearchParams_MinScore(t *testing.T) {
	p, err := ParseParams(url.Values{"q": {"x"}}, 0.6)
	if err != nil || p.MinScore != 0.6 {
		t.Fatalf("default: %+v %v", p, err)
	}
	p, err = ParseParams(url.Values{"q": {"x"}, "minScore": {" 0.25 "}}, 0.6)
	if err != nil || p.MinScore != 0.25 {
		t.Fatalf("override: %+v %v", p, err)
	}
	for _, bad := range []string{"1.5", "-0.1", "abc", "NaN", ""} {
		_, err := ParseParams(url.Values{"q": {"x"}, "minScore": {bad}}, 0.6)
		var ae *apperr.Error
		if !errors.As(err, &ae) || ae.Code != "invalid_search" {
			t.Fatalf("minScore=%q: %v", bad, err)
		}
	}
}
