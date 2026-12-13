// Package inbounddetails defines the bounded badge detail contract.
package inbounddetails

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

const (
	DefaultPageSize = 50
	MaxPageSize     = 100
)

type Category string

const (
	All      Category = "all"
	Active   Category = "active"
	Disabled Category = "disabled"
	Depleted Category = "depleted"
	Expiring Category = "expiring"
	Online   Category = "online"
)

type Query struct {
	Category Category
	Page     int
	PageSize int
	Offset   int
	Revision string
}

// Parse validates the page before any per-inbound query runs.
func Parse(category, page, size, revision string) (Query, error) {
	q := Query{Category: Category(category), Page: 1, PageSize: DefaultPageSize}
	if revision != "" {
		if len(revision) != hex.EncodedLen(sha256.Size) {
			return Query{}, errors.New("invalid badge revision")
		}
		if _, err := hex.DecodeString(revision); err != nil {
			return Query{}, errors.New("invalid badge revision")
		}
		q.Revision = strings.ToLower(revision)
	}
	switch q.Category {
	case "":
		q.Category = All
	case All, Active, Disabled, Depleted, Expiring, Online:
	default:
		return Query{}, errors.New("invalid category")
	}
	var err error
	if page != "" {
		q.Page, err = strconv.Atoi(page)
		if err != nil || q.Page < 1 {
			return Query{}, errors.New("invalid page")
		}
	}
	if size != "" {
		q.PageSize, err = strconv.Atoi(size)
		if err != nil || q.PageSize < 1 || q.PageSize > MaxPageSize {
			return Query{}, errors.New("invalid page size")
		}
	}
	if q.Page-1 > int(^uint(0)>>1)/q.PageSize {
		return Query{}, errors.New("page offset overflow")
	}
	q.Offset = (q.Page - 1) * q.PageSize
	return q, nil
}

type InboundBadgeClient struct {
	Email   string `json:"email"`
	Comment string `json:"comment"`
}

type InboundBadgePage struct {
	Items      []InboundBadgeClient `json:"items"`
	Total      int                  `json:"total"`
	Page       int                  `json:"page"`
	PageSize   int                  `json:"pageSize"`
	HasMore    bool                 `json:"hasMore"`
	ObservedAt int64                `json:"observedAt"`
	Available  bool                 `json:"available"`
	Revision   string               `json:"revision"`
	Stale      bool                 `json:"stale"`
}

// BuildPage checks that the count and bounded rows came from the same observation.
func BuildPage(q Query, rows []InboundBadgeClient, total int, observedAt int64) (InboundBadgePage, error) {
	if q.Page < 1 || q.PageSize < 1 || q.PageSize > MaxPageSize || q.Offset < 0 || total < 0 || q.Page-1 > int(^uint(0)>>1)/q.PageSize || q.Offset != (q.Page-1)*q.PageSize {
		return InboundBadgePage{}, errors.New("invalid scoped page")
	}
	expected := 0
	if q.Offset < total {
		expected = min(q.PageSize, total-q.Offset)
	}
	if len(rows) != expected {
		return InboundBadgePage{}, errors.New("inconsistent scoped count and page")
	}
	items := append([]InboundBadgeClient{}, rows...)
	return InboundBadgePage{
		Items: items, Total: total, Page: q.Page, PageSize: q.PageSize, Available: true,
		HasMore: q.Offset < total && len(items) < total-q.Offset, ObservedAt: observedAt,
	}, nil
}
