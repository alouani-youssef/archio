package search

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"archio/internal/auth"
	"archio/internal/ent"
	"archio/internal/ent/bucket"
	entsearch "archio/internal/ent/search"
	"archio/internal/ent/searchfeedback"
	"archio/internal/ent/searchresult"
	apperr "archio/pkg/errors"
	"github.com/google/uuid"
)

const maxCommentRunes = 1000

var errSearchNotFound = apperr.New(http.StatusNotFound, "search_not_found", "search not found")

type feedbackController struct{ client *ent.Client }

type feedbackRequest struct {
	Rank    *int    `json:"rank"`
	Rating  string  `json:"rating"`
	Comment *string `json:"comment"`
}

func invalidFeedback(msg string) error {
	return apperr.New(http.StatusBadRequest, "invalid_feedback", msg)
}

// rate stores or replaces the rating of one result of a search made with
// the caller's key bucket.
func (c *feedbackController) rate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr, ok := auth.SearchKeyFrom(ctx)
	if !ok {
		apperr.Write(w, apperr.New(http.StatusUnauthorized, "unauthorized", "missing or invalid search key"))
		return
	}
	// A search of another bucket looks exactly like a missing one.
	id, err := uuid.Parse(r.PathValue("searchId"))
	if err != nil {
		apperr.Write(w, errSearchNotFound)
		return
	}
	found, err := c.client.Search.Query().
		Where(entsearch.ID(id), entsearch.HasBucketWith(bucket.ID(pr.BucketID))).Exist(ctx)
	if err != nil {
		apperr.Write(w, err)
		return
	}
	if !found {
		apperr.Write(w, errSearchNotFound)
		return
	}

	var req feedbackRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		apperr.Write(w, invalidFeedback("invalid JSON body"))
		return
	}
	if req.Rank == nil {
		apperr.Write(w, invalidFeedback("rank is required"))
		return
	}
	rating := searchfeedback.Rating(req.Rating)
	if err := searchfeedback.RatingValidator(rating); err != nil {
		apperr.Write(w, invalidFeedback("rating must be relevant or not_relevant"))
		return
	}
	var comment *string
	if req.Comment != nil {
		cm := strings.TrimSpace(*req.Comment)
		if utf8.RuneCountInString(cm) > maxCommentRunes {
			apperr.Write(w, invalidFeedback("comment must be at most 1000 characters"))
			return
		}
		if cm != "" {
			comment = &cm
		}
	}
	has, err := c.client.SearchResult.Query().
		Where(searchresult.Rank(*req.Rank), searchresult.HasSearchWith(entsearch.ID(id))).Exist(ctx)
	if err != nil {
		apperr.Write(w, err)
		return
	}
	if !has {
		apperr.Write(w, invalidFeedback("rank is not a result of this search"))
		return
	}

	now := time.Now()
	err = c.client.SearchFeedback.Create().
		SetSearchID(id).SetRank(*req.Rank).SetRating(rating).SetNillableComment(comment).
		SetCreatedAt(now).SetUpdatedAt(now).
		OnConflictColumns(searchfeedback.FieldRank, searchfeedback.SearchColumn).
		Update(func(u *ent.SearchFeedbackUpsert) {
			u.UpdateRating().UpdateComment().UpdateUpdatedAt()
		}).Exec(ctx)
	if err != nil {
		apperr.Write(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
