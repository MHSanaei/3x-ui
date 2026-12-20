package service

import (
	"context"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type ClientSubLinkIdentity struct {
	ID    int    `json:"id" example:"1"`
	Email string `json:"email" example:"alice@example.com"`
	SubID string `json:"subId" example:"example-sub-id"`
}

func (s *ClientService) LookupSubLinkIdentities(ctx context.Context, emails []string) ([]ClientSubLinkIdentity, error) {
	emails = trimmedUniqueEmails(emails)
	result := make([]ClientSubLinkIdentity, 0, len(emails))
	db := database.GetDB().WithContext(ctx)
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []ClientSubLinkIdentity
		if err := db.Model(&model.ClientRecord{}).Select("id", "email", "sub_id").
			Where("email IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		result = append(result, rows...)
	}
	return result, nil
}
