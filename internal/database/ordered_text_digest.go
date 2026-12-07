package database

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"hash"
	"io"
	"strconv"

	"github.com/mattn/go-sqlite3"
)

const panelSQLiteDriver = "sqlite3-xui"

func init() {
	sql.Register(panelSQLiteDriver, &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
		return conn.RegisterAggregator("xui_ordered_text_digest", NewOrderedTextDigest, true)
	}})
}

// OrderedTextDigest hashes a sequence with byte lengths framing each value.
type OrderedTextDigest struct {
	sum hash.Hash
}

func NewOrderedTextDigest() *OrderedTextDigest {
	return &OrderedTextDigest{sum: sha256.New()}
}

func (d *OrderedTextDigest) Step(value string) {
	var buf [21]byte
	header := append(strconv.AppendInt(buf[:0], int64(len(value)), 10), ':')
	_, _ = d.sum.Write(header)
	_, _ = io.WriteString(d.sum, value)
}

func (d *OrderedTextDigest) Done() string {
	return hex.EncodeToString(d.sum.Sum(nil))
}
