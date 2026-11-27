package search

import (
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"archio/internal/schemaorg"
	apperr "archio/pkg/errors"
)

const (
	maxQueryRunes = 1000
	defaultLimit  = 10
	maxLimit      = 50

	groupByChunk   = "chunk"
	groupByVersion = "version"
)

// metaProps maps the short property names accepted in meta.<prop>.<op> to
// their IRIs. SQL only ever sees IRIs taken from this map.
var metaProps = map[string]string{
	"name":           schemaorg.Name,
	"numberOfPages":  schemaorg.NumberOfPages,
	"wordCount":      schemaorg.WordCount,
	"encodingFormat": schemaorg.EncodingFormat,
}

// numericProps are compared as numbers; the others as text.
var numericProps = map[string]bool{"numberOfPages": true, "wordCount": true}

// MetaFilter is one meta.<Prop>.<Op> condition. Values holds one entry for
// eq, gte and lte, and one or more for in.
type MetaFilter struct {
	Prop   string
	Op     string
	Values []string
}

// Params is a validated search request.
type Params struct {
	Query        string
	ContentTypes []string
	Meta         []MetaFilter
	Limit        int
	AllVersions  bool
	GroupBy      string
	// MinScore drops hits scoring below it (0 to 1; 0 keeps every hit).
	MinScore float64
}

func invalid(msg string) error {
	return apperr.New(http.StatusBadRequest, "invalid_search", msg)
}

// ParseParams validates the search query string. Unknown parameters,
// properties or ops are rejected with 400 invalid_search. defaultMinScore
// applies when minScore is not given.
func ParseParams(v url.Values, defaultMinScore float64) (Params, error) {
	p := Params{Limit: defaultLimit, GroupBy: groupByChunk, MinScore: defaultMinScore}
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic filter order and error messages
	for _, k := range keys {
		vals := v[k]
		// PostgreSQL text takes neither NUL bytes nor invalid UTF-8.
		if !validText(k) {
			return Params{}, invalid("parameter names must be valid UTF-8 without NUL bytes")
		}
		for _, val := range vals {
			if !validText(val) {
				return Params{}, invalid(strconv.Quote(k) + " must be valid UTF-8 without NUL bytes")
			}
		}
		if k == "contentType" {
			for _, ct := range vals {
				ct = strings.ToLower(strings.TrimSpace(ct))
				if ct == "" {
					return Params{}, invalid("contentType must not be empty")
				}
				p.ContentTypes = append(p.ContentTypes, ct)
			}
			continue
		}
		if len(vals) != 1 {
			return Params{}, invalid(k + " must be given once")
		}
		val := vals[0]
		switch {
		case k == "q":
			p.Query = strings.TrimSpace(val)
		case k == "limit":
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n < 1 || n > maxLimit {
				return Params{}, invalid("limit must be an integer between 1 and 50")
			}
			p.Limit = n
		case k == "allVersions":
			switch strings.ToLower(strings.TrimSpace(val)) {
			case "true", "1":
				p.AllVersions = true
			case "false", "0":
				p.AllVersions = false
			default:
				return Params{}, invalid("allVersions must be true or false")
			}
		case k == "minScore":
			f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
			if err != nil || math.IsNaN(f) || f < 0 || f > 1 {
				return Params{}, invalid("minScore must be a number between 0 and 1")
			}
			p.MinScore = f
		case k == "groupBy":
			switch g := strings.TrimSpace(val); g {
			case groupByChunk, groupByVersion:
				p.GroupBy = g
			default:
				return Params{}, invalid("groupBy must be chunk or version")
			}
		case strings.HasPrefix(k, "meta."):
			f, err := parseMeta(k, val)
			if err != nil {
				return Params{}, err
			}
			p.Meta = append(p.Meta, f)
		default:
			return Params{}, invalid("unknown parameter " + strconv.Quote(k))
		}
	}
	if n := utf8.RuneCountInString(p.Query); n < 1 || n > maxQueryRunes {
		return Params{}, invalid("q is required and must be at most 1000 characters")
	}
	return p, nil
}

func parseMeta(key, raw string) (MetaFilter, error) {
	parts := strings.Split(key, ".")
	if len(parts) != 3 {
		return MetaFilter{}, invalid("metadata filters are meta.<prop>.<op>")
	}
	prop, op := parts[1], parts[2]
	if _, ok := metaProps[prop]; !ok {
		return MetaFilter{}, invalid("unknown metadata property " + strconv.Quote(prop))
	}
	numeric := numericProps[prop]
	var values []string
	switch op {
	case "eq":
		values = []string{strings.TrimSpace(raw)}
	case "in":
		for _, s := range strings.Split(raw, ",") {
			values = append(values, strings.TrimSpace(s))
		}
	case "gte", "lte":
		if !numeric {
			return MetaFilter{}, invalid(op + " is only allowed on numberOfPages and wordCount")
		}
		values = []string{strings.TrimSpace(raw)}
	default:
		return MetaFilter{}, invalid("unknown metadata op " + strconv.Quote(op))
	}
	for _, s := range values {
		if s == "" {
			return MetaFilter{}, invalid(key + " has an empty value")
		}
		if numeric && !isFiniteNumber(s) {
			return MetaFilter{}, invalid(key + " must be a number")
		}
	}
	return MetaFilter{Prop: prop, Op: op, Values: values}, nil
}

// validText reports whether s is valid UTF-8 without NUL bytes.
func validText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

const (
	maxNumberLen = 32
	minMagnitude = 1e-300
	maxMagnitude = 1e300
)

// decimalNumber is the plain decimal syntax both Go and PostgreSQL's numeric
// input accept (no hex, underscores, Inf or NaN). Group 1 is the mantissa.
var decimalNumber = regexp.MustCompile(`^[+-]?([0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

// isFiniteNumber accepts short decimals well inside PostgreSQL's numeric
// range: zero, or a magnitude strictly between 1e-300 and 1e300.
func isFiniteNumber(s string) bool {
	if len(s) > maxNumberLen {
		return false
	}
	m := decimalNumber.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	if strings.Trim(m[1], "0.") == "" {
		// A zero mantissa is zero, accepted only without an exponent:
		// "0e99999" overflows PostgreSQL's numeric input.
		return !strings.ContainsAny(s, "eE")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return false
	}
	a := math.Abs(f)
	return a > minMagnitude && a < maxMagnitude
}
