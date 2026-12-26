package service

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var (
	nodeSnapshotBootID = uuid.NewString()
	// ErrSnapshotPartStale reports that a requested structure part no longer matches its manifest.
	ErrSnapshotPartStale = errors.New("snapshot structure part is stale")
	// ErrSnapshotRevisionInvalid reports a missing or malformed inbound snapshot_revision column.
	ErrSnapshotRevisionInvalid = errors.New("inbound snapshot revision is missing or invalid")
	// ErrSnapshotInvalidRequest reports malformed trafficSnapshot query parameters.
	ErrSnapshotInvalidRequest = errors.New("invalid snapshot request parameters")
)

type snapshotInboundVersion struct {
	ID               int
	SnapshotRevision string
	Up               int64
	Down             int64
}

type snapshotMembershipVersion struct {
	model.ClientInbound
	SnapshotRevision string
}

type nodeSnapshotOptions struct {
	// A nonempty value opts in; "0" requests the token with no cached base.
	knownStructureRevision string
	omitLastOnline         bool
	structureMode          string
}

func (s *InboundService) GetNodeTrafficSnapshot(ctx context.Context, userID int, knownRevision, knownStructureRevision string, omitLastOnline bool) (*runtime.NodeTrafficSnapshotV1, error) {
	return s.GetNodeTrafficSnapshotWithMode(ctx, userID, knownRevision, knownStructureRevision, omitLastOnline, "")
}

func (s *InboundService) GetNodeTrafficSnapshotWithMode(ctx context.Context, userID int, knownRevision, knownStructureRevision string, omitLastOnline bool, structureMode string) (*runtime.NodeTrafficSnapshotV1, error) {
	if structureMode != "" && structureMode != runtime.SnapshotStructureModePartsV1 {
		return nil, ErrSnapshotInvalidRequest
	}
	dbGen := database.ConnectionGeneration()
	guid := s.panelGuid()
	snap, err := nodeTrafficSnapshotWithGen(database.GetDB().WithContext(ctx), dbGen, userID, knownRevision, guid, nodeSnapshotOptions{
		knownStructureRevision: knownStructureRevision,
		omitLastOnline:         omitLastOnline,
		structureMode:          structureMode,
	})
	if err != nil {
		return nil, err
	}
	if database.ConnectionGeneration() != dbGen || s.panelGuid() != guid {
		return nil, ErrSnapshotPartStale
	}
	return snap, nil
}

// GetNodeTrafficSnapshotPart serves one full stored inbound matching a manifest part token.
func (s *InboundService) GetNodeTrafficSnapshotPart(ctx context.Context, userID, inboundID int, partToken string) (*model.Inbound, error) {
	if inboundID <= 0 || !IsValidSnapshotPartToken(partToken) {
		return nil, ErrSnapshotInvalidRequest
	}
	dbGen := database.ConnectionGeneration()
	guid := s.panelGuid()
	ib, err := nodeTrafficSnapshotPart(database.GetDB().WithContext(ctx), dbGen, guid, userID, inboundID, partToken)
	if err != nil {
		return nil, err
	}
	if database.ConnectionGeneration() != dbGen || s.panelGuid() != guid {
		return nil, ErrSnapshotPartStale
	}
	return ib, nil
}

func nodeTrafficSnapshotPart(db *gorm.DB, dbGen uint64, guid string, userID, inboundID int, partToken string) (*model.Inbound, error) {
	if inboundID <= 0 || !IsValidSnapshotPartToken(partToken) {
		return nil, ErrSnapshotInvalidRequest
	}
	var ib model.Inbound
	diagnostic := snapshotdiag.ServerFrom(db.Statement.Context)
	var started, entered, left time.Time
	if diagnostic != nil {
		started = time.Now()
	}
	err := readNodeSnapshot(db, func(tx *gorm.DB) error {
		if diagnostic != nil {
			entered = time.Now()
			diagnostic.Acquire = snapshotdiag.Measure(entered.Sub(started))
			defer func() {
				left = time.Now()
				diagnostic.Query = snapshotdiag.Measure(left.Sub(entered))
			}()
		}
		if err := tx.Model(&model.Inbound{}).Where("user_id = ? AND id = ?", userID, inboundID).Take(&ib).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrSnapshotPartStale
			}
			return err
		}
		expected, tokErr := snapshotInboundPartToken(dbGen, guid, userID, ib.Id, ib.SnapshotRevision)
		if tokErr != nil {
			return tokErr
		}
		if subtle.ConstantTimeCompare([]byte(expected), []byte(partToken)) != 1 {
			return ErrSnapshotPartStale
		}
		normalizeSnapshotInbound(&ib, guid)
		return nil
	})
	if diagnostic != nil {
		if entered.IsZero() {
			diagnostic.Acquire = snapshotdiag.Measure(time.Since(started))
		} else {
			diagnostic.Finish = snapshotdiag.Measure(time.Since(left))
		}
	}
	if err != nil {
		return nil, err
	}
	return &ib, nil
}

func validInboundSnapshotRevision(rev string) bool {
	if len(rev) != 32 {
		return false
	}
	var buf [16]byte
	_, err := hex.Decode(buf[:], []byte(rev))
	return err == nil
}

// IsValidSnapshotPartToken checks that token is a 64-char lowercase hex SHA-256 digest.
func IsValidSnapshotPartToken(token string) bool {
	if len(token) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func snapshotInboundPartToken(dbGen uint64, guid string, userID, inboundID int, rev string) (string, error) {
	if !validInboundSnapshotRevision(rev) {
		return "", ErrSnapshotRevisionInvalid
	}
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, value := range []any{"snapshot-inbound-part-v1", nodeSnapshotBootID, dbGen, guid, userID, inboundID, rev} {
		if err := enc.Encode(value); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func normalizeSnapshotInbound(ib *model.Inbound, guid string) {
	ib.Up = 0
	ib.Down = 0
	ib.ClientStats = nil
	if ib.OriginNodeGuid == "" && ib.NodeID == nil {
		ib.OriginNodeGuid = guid
	}
}

func nodeTrafficSnapshot(db *gorm.DB, userID int, knownRevision, guid string, options ...nodeSnapshotOptions) (*runtime.NodeTrafficSnapshotV1, error) {
	return nodeTrafficSnapshotWithGen(db, database.ConnectionGeneration(), userID, knownRevision, guid, options...)
}

type snapshotInboundRow struct {
	ID                 int
	SnapshotRevision   string
	Up, Down           int64
	MembershipRevision string
}

type nodeSnapshotRevisionState struct {
	inboundRows       []snapshotInboundRow
	clients           []runtime.NodeClientTraffic
	revision          string
	structureRevision string
}

func loadNodeSnapshotRevisionState(tx *gorm.DB, dbGen uint64, userID int, guid string, includeStructureHash bool, diagnostic *snapshotdiag.ServerAttempt) (nodeSnapshotRevisionState, error) {
	state := nodeSnapshotRevisionState{
		clients: make([]runtime.NodeClientTraffic, 0),
	}
	if err := tx.Table("inbounds ib").
		Select("ib.id, ib.snapshot_revision, ib.up, ib.down, COALESCE(m.revision, '') AS membership_revision").
		Joins("LEFT JOIN inbound_membership_revisions m ON m.inbound_id = ib.id").
		Where("ib.user_id = ?", userID).Order("ib.id").Scan(&state.inboundRows).Error; err != nil {
		return state, err
	}
	tokens := make([]string, 0, len(state.inboundRows))
	for _, row := range state.inboundRows {
		tokens = append(tokens, row.MembershipRevision)
	}
	mode, memberships, err := servingMembershipVersions(tx, userID, tokens)
	if err != nil {
		return state, err
	}
	owned := tx.Table("inbounds").Select("id").Where("user_id = ?", userID)
	attached := tx.Table("clients c").Select("c.email").Where(
		"c.email <> ? AND EXISTS (SELECT 1 FROM client_inbounds ci JOIN inbounds ib ON ib.id = ci.inbound_id WHERE ib.user_id = ? AND ci.client_id = c.id)",
		"", userID,
	)
	if err := tx.Model(&xray.ClientTraffic{}).Select("id, inbound_id, email, enable, up, down, total, expiry_time, reset, reset_day, reset_weekday, reset_max, reset_count, last_online").Where("inbound_id IN (?) OR email IN (?)", owned, attached).Order("id").Find(&state.clients).Error; err != nil {
		return state, err
	}
	var hashStarted time.Time
	if diagnostic != nil {
		hashStarted = time.Now()
	}
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, value := range []any{"serving-lifecycle-v2", nodeSnapshotBootID, dbGen, guid, userID, mode, memberships, len(state.inboundRows), len(state.clients)} {
		if err := encoder.Encode(value); err != nil {
			return state, err
		}
	}
	for _, v := range state.inboundRows {
		if err := encoder.Encode(snapshotInboundVersion{ID: v.ID, SnapshotRevision: v.SnapshotRevision}); err != nil {
			return state, err
		}
	}
	// The transport cache only needs the inbound/membership revisions and the
	// counter roster. Keep the V1 combined digest for merge reconciliation,
	// where changes to lifecycle fields still invalidate cached decisions.
	structureHash := sha256.New()
	if includeStructureHash {
		_, _ = structureHash.Write(hash.Sum(nil))
	}
	var scratch [128]byte
	for _, cs := range state.clients {
		encoded := scratch[:0]
		if includeStructureHash {
			encoded = binary.AppendVarint(encoded, int64(cs.ID))
			encoded = binary.AppendVarint(encoded, int64(cs.InboundID))
			encoded = binary.AppendUvarint(encoded, uint64(len(cs.Email)))
			_, _ = structureHash.Write(encoded)
			_, _ = structureHash.Write([]byte(cs.Email))
			encoded = scratch[:0]
		}
		for _, value := range [...]int64{
			int64(cs.ID), int64(cs.InboundID), cs.Total, cs.ExpiryTime, int64(cs.Reset),
			int64(cs.ResetDay), int64(cs.ResetWeekday), int64(cs.ResetMax), int64(cs.ResetCount),
		} {
			encoded = binary.AppendVarint(encoded, value)
		}
		enabled := byte(0)
		if cs.Enable {
			enabled = 1
		}
		encoded = append(encoded, enabled)
		encoded = binary.AppendUvarint(encoded, uint64(len(cs.Email)))
		_, _ = hash.Write(encoded)
		_, _ = hash.Write([]byte(cs.Email))
	}
	state.revision = hex.EncodeToString(hash.Sum(nil))
	if includeStructureHash {
		state.structureRevision = hex.EncodeToString(structureHash.Sum(nil))
	}
	if diagnostic != nil {
		diagnostic.Hash = snapshotdiag.Measure(time.Since(hashStarted))
	}
	return state, nil
}

func nodeTrafficSnapshotWithGen(db *gorm.DB, dbGen uint64, userID int, knownRevision, guid string, options ...nodeSnapshotOptions) (*runtime.NodeTrafficSnapshotV1, error) {
	var opts nodeSnapshotOptions
	if len(options) != 0 {
		opts = options[0]
	}
	result := &runtime.NodeTrafficSnapshotV1{Version: 1, Clients: make([]runtime.NodeClientTraffic, 0), InboundTraffic: make([]runtime.NodeInboundTraffic, 0)}
	diagnostic := snapshotdiag.ServerFrom(db.Statement.Context)
	var entered, left time.Time
	var started time.Time
	if diagnostic != nil {
		started = time.Now()
	}
	err := readNodeSnapshot(db, func(tx *gorm.DB) error {
		if diagnostic != nil {
			entered = time.Now()
			diagnostic.Acquire = snapshotdiag.Measure(entered.Sub(started))
			defer func() {
				left = time.Now()
				diagnostic.Query = snapshotdiag.Measure(left.Sub(entered) - diagnostic.Hash.Elapsed())
			}()
		}
		state, err := loadNodeSnapshotRevisionState(tx, dbGen, userID, guid, opts.knownStructureRevision != "", diagnostic)
		if err != nil {
			return err
		}
		inboundRows := state.inboundRows
		result.Clients = state.clients
		for _, v := range inboundRows {
			result.InboundTraffic = append(result.InboundTraffic, runtime.NodeInboundTraffic{ID: v.ID, Up: v.Up, Down: v.Down})
		}
		result.Revision = state.revision
		sendStructure := result.Revision != knownRevision
		if opts.knownStructureRevision != "" {
			result.StructureRevision = state.structureRevision
			sendStructure = result.StructureRevision != opts.knownStructureRevision
		}
		if sendStructure {
			structure := &runtime.NodeSnapshotStructure{Attachments: make([]runtime.NodeSnapshotAttachment, 0)}
			if opts.structureMode == runtime.SnapshotStructureModePartsV1 && len(inboundRows) > 0 {
				refs := make([]runtime.NodeSnapshotInboundRef, 0, len(inboundRows))
				for _, row := range inboundRows {
					token, tokErr := snapshotInboundPartToken(dbGen, guid, userID, row.ID, row.SnapshotRevision)
					if tokErr != nil {
						return tokErr
					}
					refs = append(refs, runtime.NodeSnapshotInboundRef{ID: row.ID, Token: token})
				}
				structure.InboundRefs = refs
			} else {
				structure.Inbounds = make([]*model.Inbound, 0)
				if err := tx.Model(&model.Inbound{}).Where("user_id = ?", userID).Order("id").Find(&structure.Inbounds).Error; err != nil {
					return err
				}
				for _, ib := range structure.Inbounds {
					normalizeSnapshotInbound(ib, guid)
				}
			}
			if err := tx.Table("client_inbounds ci").Select("ci.inbound_id, c.email").Joins("JOIN clients c ON c.id = ci.client_id").Joins("JOIN inbounds ib ON ib.id = ci.inbound_id").Where("ib.user_id = ?", userID).Order("ci.inbound_id, ci.client_id").Scan(&structure.Attachments).Error; err != nil {
				return err
			}
			result.Structure = structure
		}
		if opts.omitLastOnline {
			return nil
		}
		result.LastOnlineMap, err = clientsLastOnline(tx)
		return err
	})
	if diagnostic != nil {
		if entered.IsZero() {
			diagnostic.Acquire = snapshotdiag.Measure(time.Since(started))
		} else {
			diagnostic.Finish = snapshotdiag.Measure(time.Since(left))
		}
	}
	return result, err
}

// servingMembershipVersions uses the same durable membership tokens as the
// master revision check. When any token is missing or malformed, use the full
// projection rather than risk omitting a changed structure.
func servingMembershipVersions(tx *gorm.DB, userID int, tokens []string) (string, any, error) {
	var decoded [16]byte
	for _, token := range tokens {
		if len(token) == 2*len(decoded) {
			if _, err := hex.Decode(decoded[:], []byte(token)); err == nil {
				continue
			}
		}
		var links []snapshotMembershipVersion
		err := tx.Table("client_inbounds ci").Select("ci.*, c.snapshot_revision").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds ib ON ib.id = ci.inbound_id").
			Where("ib.user_id = ?", userID).Order("ci.inbound_id, ci.client_id").Scan(&links).Error
		return "serving-full-memberships-v1", links, err
	}
	var clients []struct {
		ClientID         int
		SnapshotRevision string
	}
	err := tx.Raw(`SELECT c.id AS client_id, c.snapshot_revision
		FROM (SELECT DISTINCT ci.client_id FROM client_inbounds ci
		JOIN inbounds ib ON ib.id = ci.inbound_id WHERE ib.user_id = ?) attached
		JOIN clients c ON c.id = attached.client_id ORDER BY c.id`, userID).Scan(&clients).Error
	return "serving-membership-tokens-v1", struct {
		Tokens  []string
		Clients any
	}{tokens, clients}, err
}

// SQLite's default write transaction is IMMEDIATE; snapshots need a deferred WAL reader.
func readNodeSnapshot(db *gorm.DB, read func(*gorm.DB) error) error {
	if db.Name() != database.DialectSQLite {
		return db.Transaction(read, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	}
	return db.Connection(func(conn *gorm.DB) error {
		conn = conn.Session(&gorm.Session{NewDB: true})
		if err := conn.Exec("BEGIN DEFERRED").Error; err != nil {
			return err
		}
		committed := false
		defer func() {
			if !committed {
				_ = conn.WithContext(context.Background()).Exec("ROLLBACK").Error
			}
		}()
		if err := read(conn); err != nil {
			return err
		}
		if err := conn.Exec("COMMIT").Error; err != nil {
			return err
		}
		committed = true
		return nil
	})
}
