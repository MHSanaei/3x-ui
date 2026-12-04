package service

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type clientDeleteTarget struct {
	id       int
	identity string
}

func (t clientDeleteTarget) check(tx *gorm.DB, email string) error {
	if t.identity == "" {
		var currentID int
		if err := tx.Model(&model.ClientRecord{}).Select("id").Where("email = ?", email).Scan(&currentID).Error; err != nil {
			return err
		}
		if currentID != t.id {
			return errClientDeleteIncarnationChanged
		}
		return nil
	}
	current, err := (&ClientService{}).GetRecordByEmail(tx, email)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errClientDeleteIncarnationChanged
	}
	if err != nil {
		return err
	}
	if current.Id != t.id || current.ClientDeleteVersion() != t.identity {
		return errClientDeleteIncarnationChanged
	}
	return nil
}

// BindNodeClientDelete finds a matching receiver record, or zero for verification-only replay.
func (s *ClientService) BindNodeClientDelete(ctx context.Context, email, identity string) (int, string, error) {
	record, err := s.GetRecordByEmail(database.GetDB().WithContext(ctx), email)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	if identity == "" || record.ClientDeleteIdentity() != identity {
		return 0, "", errClientDeleteIncarnationChanged
	}
	return record.Id, record.ClientDeleteVersion(), nil
}

// DeleteBoundNodeClient reuses the originally bound row across timeouts and lost replies.
func (s *ClientService) DeleteBoundNodeClient(ctx context.Context, inbounds *InboundService, email, identity string, recordID int) (bool, error) {
	current, err := s.GetRecordByEmail(database.GetDB().WithContext(ctx), email)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, &clientAlreadyAbsentError{errors.New("bound client has no desired record")}
	}
	if err != nil {
		return false, err
	}
	if current.Id != recordID || recordID <= 0 || identity == "" || current.ClientDeleteVersion() != identity {
		return false, errClientDeleteIncarnationChanged
	}
	return s.deleteClient(ctx, inbounds, recordID, false, email, identity)
}
