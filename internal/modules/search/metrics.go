package search

import (
	"context"
	"database/sql"
	"math"
	"net/http"
	"strconv"
	"time"

	"archio/internal/auth"
	"archio/internal/ent"
	"archio/internal/modules/buckets"
	apperr "archio/pkg/errors"
)

const defaultMetricsWindow = 7 * 24 * time.Hour

// precisionKs are the rank cut-offs reported; overall has no cut-off.
var precisionKs = []int{1, 3, 5, 10}

const noCutoff = math.MaxInt32

type metricsController struct {
	client *ent.Client
	db     *sql.DB
}

type metricsResponse struct {
	From                 time.Time           `json:"from"`
	To                   time.Time           `json:"to"`
	Searches             int                 `json:"searches"`
	SearchesWithFeedback int                 `json:"searchesWithFeedback"`
	FeedbackRate         *float64            `json:"feedbackRate"`
	PrecisionAtK         map[string]*float64 `json:"precisionAtK"`
	MeanReciprocalRank   *float64            `json:"meanReciprocalRank"`
	ZeroResultSearches   int                 `json:"zeroResultSearches"`
	LatencyMs            latencyMetrics      `json:"latencyMs"`
}

type latencyMetrics struct {
	P50 *float64 `json:"p50"`
	P95 *float64 `json:"p95"`
}

func parseRange(q map[string][]string, now time.Time) (from, to time.Time, err error) {
	one := func(k string) (string, bool, error) {
		v := q[k]
		if len(v) == 0 {
			return "", false, nil
		}
		if len(v) != 1 {
			return "", false, invalid(k + " must be given once")
		}
		return v[0], true, nil
	}
	to = now
	if s, ok, err := one("to"); err != nil {
		return from, to, err
	} else if ok {
		if to, err = time.Parse(time.RFC3339, s); err != nil {
			return from, to, invalid("to must be an RFC 3339 timestamp")
		}
	}
	from = to.Add(-defaultMetricsWindow)
	if s, ok, err := one("from"); err != nil {
		return from, to, err
	} else if ok {
		if from, err = time.Parse(time.RFC3339, s); err != nil {
			return from, to, invalid("from must be an RFC 3339 timestamp")
		}
	}
	for k := range q {
		if k != "from" && k != "to" {
			return from, to, invalid("unknown parameter " + k)
		}
	}
	if from.After(to) {
		return from, to, invalid("from must not be after to")
	}
	return from, to, nil
}

func (c *metricsController) get(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid, ok := auth.GroupFrom(ctx)
	if !ok {
		apperr.Write(w, apperr.New(http.StatusUnauthorized, "unauthorized", "missing or invalid api key"))
		return
	}
	b, err := buckets.Resolve(ctx, c.client, gid, r.PathValue("bucket"))
	if err != nil {
		apperr.Write(w, err)
		return
	}
	from, to, err := parseRange(r.URL.Query(), time.Now().UTC())
	if err != nil {
		apperr.Write(w, err)
		return
	}
	out, err := computeMetrics(ctx, c.db, b.ID, from, to)
	if err != nil {
		apperr.Write(w, err)
		return
	}
	out.From, out.To = from.UTC(), to.UTC()
	apperr.WriteJSON(w, http.StatusOK, out)
}

func round(f sql.NullFloat64, places int) *float64 {
	if !f.Valid {
		return nil
	}
	p := math.Pow10(places)
	v := math.Round(f.Float64*p) / p
	return &v
}

// All three queries aggregate in SQL, so memory stays constant however
// many searches and ratings the range holds.
const (
	// searchesInRange selects the bucket's searches with from <= created_at < to.
	searchesInRange = `SELECT id, result_count, latency_ms FROM searches
	WHERE bucket_searches = $1 AND created_at >= $2 AND created_at < $3`

	summarySQL = `WITH s AS (` + searchesInRange + `)
SELECT count(*),
       count(*) FILTER (WHERE EXISTS (SELECT 1 FROM search_feedbacks f WHERE f.search_feedback = s.id)),
       count(*) FILTER (WHERE result_count = 0),
       percentile_cont(0.5)  WITHIN GROUP (ORDER BY latency_ms),
       percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms)
FROM s`

	// precision@k: per search, relevant / rated among its ratings at rank <= k;
	// then the mean over the searches that have at least one such rating.
	precisionSQL = `WITH s AS (` + searchesInRange + `),
per_search AS (
    SELECT ks.k, f.search_feedback AS sid, avg((f.rating = 'relevant')::int::float8) AS p
    FROM search_feedbacks f
    JOIN s ON s.id = f.search_feedback
    JOIN unnest($4::int[]) AS ks(k) ON f.rank <= ks.k
    GROUP BY ks.k, f.search_feedback
)
SELECT k, avg(p) FROM per_search GROUP BY k`

	// MRR: per search, 1 / lowest rank rated relevant; mean over searches with one.
	mrrSQL = `WITH s AS (` + searchesInRange + `)
SELECT avg(1.0 / r)::float8 FROM (
    SELECT min(f.rank) AS r
    FROM search_feedbacks f
    JOIN s ON s.id = f.search_feedback
    WHERE f.rating = 'relevant'
    GROUP BY f.search_feedback
) m`
)

func computeMetrics(ctx context.Context, db *sql.DB, bucketID int, from, to time.Time) (*metricsResponse, error) {
	out := &metricsResponse{PrecisionAtK: map[string]*float64{
		"1": nil, "3": nil, "5": nil, "10": nil, "overall": nil,
	}}
	var p50, p95 sql.NullFloat64
	if err := db.QueryRowContext(ctx, summarySQL, bucketID, from, to).
		Scan(&out.Searches, &out.SearchesWithFeedback, &out.ZeroResultSearches, &p50, &p95); err != nil {
		return nil, err
	}
	out.LatencyMs = latencyMetrics{P50: round(p50, 1), P95: round(p95, 1)}
	if out.Searches > 0 {
		out.FeedbackRate = round(sql.NullFloat64{Float64: float64(out.SearchesWithFeedback) / float64(out.Searches), Valid: true}, 6)
	}

	ks := make([]int32, 0, len(precisionKs)+1)
	for _, k := range precisionKs {
		ks = append(ks, int32(k))
	}
	ks = append(ks, noCutoff)
	rows, err := db.QueryContext(ctx, precisionSQL, bucketID, from, to, ks)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k int
		var p sql.NullFloat64
		if err := rows.Scan(&k, &p); err != nil {
			return nil, err
		}
		name := "overall"
		if k != noCutoff {
			name = strconv.Itoa(k)
		}
		out.PrecisionAtK[name] = round(p, 6)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var mrr sql.NullFloat64
	if err := db.QueryRowContext(ctx, mrrSQL, bucketID, from, to).Scan(&mrr); err != nil {
		return nil, err
	}
	out.MeanReciprocalRank = round(mrr, 6)
	return out, nil
}
