package search

import (
	"net/http"
	"time"

	"archio/internal/auth"
	apperr "archio/pkg/errors"
)

type searchController struct {
	svc           *service
	publicBaseURL string
}

type searchResponse struct {
	SearchID string      `json:"searchId,omitempty"`
	Results  []hitResult `json:"results"`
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
	Position int      `json:"position"`
	Content  string   `json:"content"`
	Headings []string `json:"headings"`
	Pages    []int    `json:"pages"`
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
	p, err := ParseParams(r.URL.Query())
	if err != nil {
		apperr.Write(w, err)
		return
	}
	id, hits, err := c.svc.run(ctx, pr, p)
	if err != nil {
		if ctx.Err() != nil {
			return // the caller is gone; nothing to answer
		}
		apperr.Write(w, err)
		return
	}
	out := searchResponse{Results: make([]hitResult, 0, len(hits))}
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
			Rank:     h.Rank,
			Score:    h.Score,
			Chunk:    hitChunk{Position: h.ChunkPosition, Content: h.Content, Headings: headings, Pages: pages},
			Version:  hitVersion{ID: vid, ContentType: h.ContentType, CreatedAt: h.VersionCreatedAt.UTC(), ReadURL: c.publicBaseURL + "/v1/objects/" + vid},
			Object:   hitObject{Key: h.ObjectKey},
			Metadata: h.Metadata,
			AlsoAt:   h.AlsoAt,
		})
	}
	apperr.WriteJSON(w, http.StatusOK, out)
}
