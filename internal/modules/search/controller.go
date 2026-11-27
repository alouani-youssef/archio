package search

import (
	"net/http"
	"time"

	"archio/internal/auth"
	"archio/internal/chunkquality"
	apperr "archio/pkg/errors"
)

type searchController struct {
	svc           *service
	publicBaseURL string
	// minScore is the default minScore (SEARCH_MIN_SCORE).
	minScore float64
}

type searchResponse struct {
	SearchID string         `json:"searchId,omitempty"`
	Query    string         `json:"query"`
	Params   map[string]any `json:"params"`
	Count    int            `json:"count"`
	Stats    searchStats    `json:"stats"`
	Notice   *Notice        `json:"notice"`
	Results  []hitResult    `json:"results"`
}

type searchStats struct {
	VersionsSearched int `json:"versionsSearched"`
	BelowMinScore    int `json:"belowMinScore"`
}

type hitResult struct {
	Rank     int            `json:"rank"`
	Score    float64        `json:"score"`
	Chunk    hitChunk       `json:"chunk"`
	Version  hitVersion     `json:"version"`
	Object   hitObject      `json:"object"`
	Metadata map[string]any `json:"metadata"`
	AlsoAt   []string       `json:"alsoAt,omitempty"`
}

type hitChunk struct {
	Position int          `json:"position"`
	Content  string       `json:"content"`
	Headings []string     `json:"headings"`
	Pages    []int        `json:"pages"`
	Quality  chunkQuality `json:"quality"`
}

// chunkQuality is the chunk's quality verdict (accepted or flagged; rejected
// chunks are never returned) and the rules it failed.
type chunkQuality struct {
	Verdict chunkquality.Verdict  `json:"verdict"`
	Reasons []chunkquality.Reason `json:"reasons"`
}

type hitVersion struct {
	ID          string    `json:"id"`
	ContentType string    `json:"contentType"`
	CreatedAt   time.Time `json:"createdAt"`
	ReadURL     string    `json:"readUrl"`
}

type hitObject struct {
	Key string `json:"key"`
}

func (c *searchController) search(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// The bucket comes only from the authenticated search key.
	pr, ok := auth.SearchKeyFrom(ctx)
	if !ok {
		apperr.Write(w, apperr.New(http.StatusUnauthorized, "unauthorized", "missing or invalid search key"))
		return
	}
	p, err := ParseParams(r.URL.Query(), c.minScore)
	if err != nil {
		apperr.Write(w, err)
		return
	}
	id, res, err := c.svc.run(ctx, pr, p)
	if err != nil {
		if ctx.Err() != nil {
			return // the caller is gone; nothing to answer
		}
		apperr.Write(w, err)
		return
	}
	hits := res.Hits
	out := searchResponse{
		Query:   p.Query,
		Params:  storedParams(p),
		Count:   len(hits),
		Stats:   searchStats{VersionsSearched: res.VersionsSearched, BelowMinScore: res.BelowMinScore},
		Notice:  res.Notice,
		Results: make([]hitResult, 0, len(hits)),
	}
	if id != nil {
		out.SearchID = id.String()
	}
	for _, h := range hits {
		vid := h.VersionID.String()
		headings, pages := h.Headings, h.Pages
		if headings == nil {
			headings = []string{}
		}
		if pages == nil {
			pages = []int{}
		}
		out.Results = append(out.Results, hitResult{
			Rank:  h.Rank,
			Score: h.Score,
			Chunk: hitChunk{Position: h.ChunkPosition, Content: h.Content, Headings: headings, Pages: pages,
				Quality: chunkQuality{Verdict: h.Quality, Reasons: h.QualityReasons}},
			Version:  hitVersion{ID: vid, ContentType: h.ContentType, CreatedAt: h.VersionCreatedAt.UTC(), ReadURL: c.publicBaseURL + "/v1/objects/" + vid},
			Object:   hitObject{Key: h.ObjectKey},
			Metadata: h.Metadata,
			AlsoAt:   h.AlsoAt,
		})
	}
	apperr.WriteJSON(w, http.StatusOK, out)
}
