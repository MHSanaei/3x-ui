package service

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

func TestNodeAccountingCommitClassification(t *testing.T) {
	conflict := &pgconn.PgError{Code: "40001"}
	for _, tc := range []struct {
		name      string
		err       error
		wantRetry bool
	}{
		{"explicit rejection", conflict, true},
		{"wrapped rejection", fmt.Errorf("unknown commit outcome: %w", conflict), false},
		{"lost acknowledgement", io.ErrUnexpectedEOF, false},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := nodeAccountingCommitError(database.DialectPostgres, tc.err)
			var retry *nodeAccountingConflict
			if errors.As(got, &retry) != tc.wantRetry || !errors.Is(got, tc.err) {
				t.Fatalf("commit result %v, retry=%t", got, retry != nil)
			}
		})
	}
}
