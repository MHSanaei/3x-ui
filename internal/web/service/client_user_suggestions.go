package service

import (
	"context"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const clientEmailSuggestionLimit = 50

type ClientEmailSuggestions struct {
	Emails []string `json:"emails" example:"[\"alice@example.com\",\"bob@example.com\"]"`
}

func (s *ClientService) ListUserSuggestions(ctx context.Context, search string) (ClientEmailSuggestions, error) {
	query := database.GetDB().WithContext(ctx).Model(&model.ClientRecord{}).Where("email <> ''")
	if search = strings.TrimSpace(search); search != "" {
		like := func(value string) string { return "%" + escapeLikeLiteral(value) + "%" }
		variants := caseVariants(search)
		conditions := []string{"LOWER(email) LIKE ? ESCAPE '\\'"}
		args := []any{like(variants[0])}
		for _, variant := range variants {
			conditions = append(conditions, "email LIKE ? ESCAPE '\\'")
			args = append(args, like(variant))
		}
		query = query.Where("("+strings.Join(conditions, " OR ")+")", args...)
	}
	result := ClientEmailSuggestions{Emails: make([]string, 0, clientEmailSuggestionLimit)}
	err := query.Order("email").Limit(clientEmailSuggestionLimit).Pluck("email", &result.Emails).Error
	return result, err
}
