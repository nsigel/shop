package rakuten

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/saucesteals/shop"
)

const (
	reviewListPath        = "review/list/v3"
	reviewListFeatureKey  = "reviewListInfo"
	defaultReviewPageSize = 20
	maxReviewPageSize     = 30
	maxReviewPage         = 100
)

type reviewListData struct {
	Summary reviewListSummary `json:"summary"`
	Reviews []bffReview       `json:"reviews"`
}

type reviewListSummary struct {
	Total            int64                   `json:"total"`
	PageCount        int64                   `json:"pageCount"`
	EvaluationTotals []reviewEvaluationTotal `json:"evaluationTotals"`
}

type reviewEvaluationTotal struct {
	EvaluationNumber int   `json:"evaluationNumber"`
	Count            int64 `json:"count"`
}

type bffReview struct {
	Nickname         string           `json:"nickname"`
	Theme            string           `json:"theme"`
	Body             string           `json:"body"`
	UserEvaluation   json.RawMessage  `json:"userEvaluation"`
	RegTime          string           `json:"regTime"`
	BuyFlag          int64            `json:"buyFlag"`
	JudgementOkCount int64            `json:"judgementOkCount"`
	Images           []bffReviewImage `json:"images"`
	VariantInfo      string           `json:"variantInfo"`
	ShopReply        string           `json:"shopReply"`
	AgeDisplay       string           `json:"ageDisplay"`
}

type bffReviewImage struct {
	URL          string `json:"url"`
	ThumbnailURL string `json:"thumbnailUrl"`
	Title        string `json:"title"`
}

// Reviews fetches customer reviews for a Rakuten Ichiba product.
func (s *Store) Reviews(ctx context.Context, productID string, opts *shop.ReviewsQuery) (*shop.ReviewsResult, error) {
	ref, err := parseItemID(productID)
	if err != nil {
		return nil, err
	}

	if opts == nil {
		opts = &shop.ReviewsQuery{}
	}

	if opts.Rating != nil && (*opts.Rating < 1 || *opts.Rating > 5) {
		return nil, shop.Errorf(shop.ErrInvalidInput, "review rating filter must be between 1 and 5, got %d", *opts.Rating)
	}
	if opts.Page < 0 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "page must be non-negative")
	}
	if opts.Page > maxReviewPage {
		return nil, shop.Errorf(shop.ErrInvalidInput, "page must not exceed %d", maxReviewPage)
	}
	if opts.PageSize < 0 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "pageSize must be non-negative")
	}

	sortParam, err := mapReviewSort(opts.Sort)
	if err != nil {
		return nil, err
	}

	page := opts.Page
	if page == 0 {
		page = 1
	}
	hits := clampPageSize(opts.PageSize, defaultReviewPageSize, maxReviewPageSize)

	commonParams := map[string]any{
		"shopId":                ref.ShopID,
		"itemId":                ref.ItemID,
		"sort":                  sortParam,
		"checkDisplayCondition": true,
	}
	if opts.Rating != nil {
		commonParams["minEvaluation"] = *opts.Rating
		commonParams["maxEvaluation"] = *opts.Rating
	}

	req := bffEnvelopeRequest{
		Common: bffCommon{Params: commonParams},
		Features: map[string]bffFeatureRequest{
			reviewListFeatureKey: {
				Params: map[string]any{
					"page":      page,
					"hits":      hits,
					"imageFlag": 0,
				},
			},
		},
	}

	var data reviewListData
	if err := s.doBFFGuest(ctx, reviewListPath, req, reviewListFeatureKey, &data); err != nil {
		return nil, err
	}

	rating := buildReviewRating(data.Summary)

	reviews := make([]shop.Review, 0, len(data.Reviews))
	for i, r := range data.Reviews {
		var imgs []shop.Image
		for _, img := range r.Images {
			u := strings.TrimSpace(img.URL)
			if u == "" {
				u = strings.TrimSpace(img.ThumbnailURL)
			}
			if u == "" {
				continue
			}
			imgs = append(imgs, shop.Image{
				URL: u,
				Alt: strings.TrimSpace(img.Title),
			})
		}

		var attrs map[string]any
		if v := strings.TrimSpace(r.VariantInfo); v != "" {
			if attrs == nil {
				attrs = make(map[string]any)
			}
			attrs["variantInfo"] = v
		}
		if v := strings.TrimSpace(r.ShopReply); v != "" {
			if attrs == nil {
				attrs = make(map[string]any)
			}
			attrs["shopReply"] = v
		}
		if v := strings.TrimSpace(r.AgeDisplay); v != "" {
			if attrs == nil {
				attrs = make(map[string]any)
			}
			attrs["ageDisplay"] = v
		}

		reviews = append(reviews, shop.Review{
			ID:         fmt.Sprintf("%d:%d:%d", ref.ShopID, ref.ItemID, (page-1)*hits+i+1),
			Author:     strings.TrimSpace(r.Nickname),
			Title:      strings.TrimSpace(r.Theme),
			Body:       strings.TrimSpace(r.Body),
			Rating:     parseUserEvaluation(r.UserEvaluation),
			Date:       strings.TrimSpace(r.RegTime),
			Verified:   r.BuyFlag > 0,
			Helpful:    int(r.JudgementOkCount),
			Images:     imgs,
			Attributes: attrs,
		})
	}

	var hasMore bool
	if len(reviews) > 0 {
		if data.Summary.PageCount > 0 {
			hasMore = int64(page) < data.Summary.PageCount
		} else {
			hasMore = int64((page-1)*hits+len(reviews)) < data.Summary.Total
		}
	}

	return &shop.ReviewsResult{
		Rating:  rating,
		Reviews: reviews,
		Page:    page,
		HasMore: hasMore,
	}, nil
}

func mapReviewSort(sort shop.ReviewSort) (string, error) {
	switch sort {
	case "", shop.ReviewSortRecent:
		return "-regtime", nil
	case shop.ReviewSortHelpful:
		return "-judgment", nil
	case shop.ReviewSortRating:
		return "-evaluation", nil
	default:
		return "", shop.Errorf(shop.ErrInvalidInput, "unsupported review sort %q", sort)
	}
}

func buildReviewRating(summary reviewListSummary) shop.Rating {
	rating := shop.Rating{
		Count: int(summary.Total),
	}

	var counts [6]int64
	var evalTotal int64
	var weighted int64
	for _, et := range summary.EvaluationTotals {
		if et.EvaluationNumber < 1 || et.EvaluationNumber > 5 || et.Count <= 0 {
			continue
		}
		counts[et.EvaluationNumber] += et.Count
		evalTotal += et.Count
		weighted += int64(et.EvaluationNumber) * et.Count
	}

	if evalTotal > 0 {
		if rating.Count <= 0 {
			rating.Count = int(evalTotal)
		}
		rating.Average = math.Round((float64(weighted)/float64(evalTotal))*100) / 100
		pct := func(c int64) float64 {
			return math.Round((float64(c)*100.0/float64(evalTotal))*100) / 100
		}
		rating.Stars = &shop.StarBreakdown{
			Five:  pct(counts[5]),
			Four:  pct(counts[4]),
			Three: pct(counts[3]),
			Two:   pct(counts[2]),
			One:   pct(counts[1]),
		}
	}

	return rating
}

func parseUserEvaluation(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}

	var f float64
	var ok bool

	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		s = strings.TrimSpace(s)
		if parsed, err := strconv.ParseFloat(s, 64); err == nil {
			f = parsed
			ok = true
		}
	} else if err := json.Unmarshal(trimmed, &f); err == nil {
		ok = true
	}

	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}

	rounded := int(math.Round(f))
	if rounded < 0 {
		return 0
	}
	if rounded > 5 {
		return 5
	}

	return rounded
}
