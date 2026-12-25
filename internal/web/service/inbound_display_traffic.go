package service

import (
	"fmt"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
)

const (
	inboundDisplayTrafficSources = `
  SELECT t.inbound_id AS scope_id, t.id, t.email, t.up, t.down, t.total, t.expiry_time, 0 AS priority
  FROM client_traffics t WHERE t.inbound_id IN ?
  UNION ALL
  SELECT ci.inbound_id AS scope_id, t.id, t.email, t.up, t.down, t.total, t.expiry_time, 1 AS priority
  FROM client_inbounds ci JOIN clients c ON c.id = ci.client_id
  JOIN client_traffics t ON t.email = c.email
  WHERE ci.inbound_id IN ? AND COALESCE(t.inbound_id, 0) <> ci.inbound_id`
	inboundOwnDisplayTrafficSQL = `
		SELECT id, COALESCE(inbound_id, 0), email, COALESCE(up, 0), COALESCE(down, 0), COALESCE(total, 0), COALESCE(expiry_time, 0)
		FROM client_traffics
		WHERE inbound_id IN ? AND email IS NOT NULL AND email <> ''`
	inboundLinkedDisplayTrafficSQL = `
		SELECT c.id, t.id, COALESCE(t.inbound_id, 0), t.email, COALESCE(t.up, 0), COALESCE(t.down, 0), COALESCE(t.total, 0), COALESCE(t.expiry_time, 0)
		FROM clients c
		JOIN client_traffics t ON t.email = c.email
		WHERE c.id IN (SELECT DISTINCT ci.client_id FROM client_inbounds ci WHERE ci.inbound_id IN ?)`
	inboundLinkedMembershipPairsSQL = `
		SELECT inbound_id, client_id
		FROM client_inbounds
		WHERE inbound_id IN ?`
	maxDenseTrafficBitsetBytes = 4 << 20
)

type compactDisplayTraffic struct {
	id         int
	inboundID  int
	email      string
	lowerEmail string
	up         int64
	down       int64
	total      int64
	expiryTime int64
}

type inboundDisplayTrafficIndex struct {
	counters        []compactDisplayTraffic
	inboundIdxByID  map[int]int
	singleByLower   map[string]int32
	ambiguousLower  map[string]struct{}
	ownPriority0    map[int]map[string]int32
	linkedPriority1 map[int]map[string]int32
	wordsPerInbound int
	linkedBits      []uint64
	linkedSparse    []map[int32]struct{}
}

func (idx *inboundDisplayTrafficIndex) lookupFor(inboundID int) func(lowerEmail string) inboundsummary.Traffic {
	if idx == nil || len(idx.counters) == 0 {
		return nil
	}
	ibIdx, ok := idx.inboundIdxByID[inboundID]
	if !ok {
		return nil
	}
	hasAmbiguous := len(idx.ambiguousLower) > 0
	var ownAmb, linkedAmb map[string]int32
	if hasAmbiguous {
		ownAmb = idx.ownPriority0[ibIdx]
		linkedAmb = idx.linkedPriority1[ibIdx]
	}
	baseWord := ibIdx * idx.wordsPerInbound
	var sparse map[int32]struct{}
	if idx.linkedSparse != nil {
		sparse = idx.linkedSparse[ibIdx]
	}
	return func(lowerEmail string) inboundsummary.Traffic {
		if hasAmbiguous {
			if _, amb := idx.ambiguousLower[lowerEmail]; amb {
				if tIdx, found := ownAmb[lowerEmail]; found {
					c := &idx.counters[tIdx]
					return inboundsummary.Traffic{Up: c.up, Down: c.down, Total: c.total, ExpiryTime: c.expiryTime}
				}
				if tIdx, found := linkedAmb[lowerEmail]; found {
					c := &idx.counters[tIdx]
					return inboundsummary.Traffic{Up: c.up, Down: c.down, Total: c.total, ExpiryTime: c.expiryTime}
				}
				return inboundsummary.Traffic{}
			}
		}
		tIdx, found := idx.singleByLower[lowerEmail]
		if !found {
			return inboundsummary.Traffic{}
		}
		c := &idx.counters[tIdx]
		if c.inboundID == inboundID {
			return inboundsummary.Traffic{Up: c.up, Down: c.down, Total: c.total, ExpiryTime: c.expiryTime}
		}
		if idx.linkedBits != nil {
			if idx.linkedBits[baseWord+int(tIdx>>6)]&(uint64(1)<<(uint(tIdx)&63)) != 0 {
				return inboundsummary.Traffic{Up: c.up, Down: c.down, Total: c.total, ExpiryTime: c.expiryTime}
			}
		} else if sparse != nil {
			if _, ok := sparse[tIdx]; ok {
				return inboundsummary.Traffic{Up: c.up, Down: c.down, Total: c.total, ExpiryTime: c.expiryTime}
			}
		}
		return inboundsummary.Traffic{}
	}
}

// buildInboundDisplayTrafficIndex loads each unique traffic counter once and streams membership pairs.
// Precedence matches the badge SQL: inbound's own counter beats linked counters, then higher traffic ID wins.
func buildInboundDisplayTrafficIndex(db *gorm.DB, ids []int, freshSince int64) (*inboundDisplayTrafficIndex, error) {
	return buildInboundDisplayTrafficIndexWithBudget(db, ids, freshSince, maxDenseTrafficBitsetBytes)
}

func buildInboundDisplayTrafficIndexWithBudget(db *gorm.DB, ids []int, freshSince int64, denseBudget int64) (*inboundDisplayTrafficIndex, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	inboundIdxByID := make(map[int]int, len(ids))
	uniqueIDs := make([]int, 0, len(ids))
	for _, id := range ids {
		if _, exists := inboundIdxByID[id]; !exists {
			inboundIdxByID[id] = len(uniqueIDs)
			uniqueIDs = append(uniqueIDs, id)
		}
	}

	idx := &inboundDisplayTrafficIndex{
		inboundIdxByID: inboundIdxByID,
		singleByLower:  make(map[string]int32),
	}
	seenByID := make(map[int]int32)
	addCounter := func(id, inboundID int, email string, up, down, total, expiryTime int64) int32 {
		if email == "" {
			return -1
		}
		if existing, ok := seenByID[id]; ok {
			return existing
		}
		lower := inboundsummary.FoldEmail(email)
		tIdx := int32(len(idx.counters))
		idx.counters = append(idx.counters, compactDisplayTraffic{
			id: id, inboundID: inboundID, email: email, lowerEmail: lower,
			up: up, down: down, total: total, expiryTime: expiryTime,
		})
		seenByID[id] = tIdx
		if _, amb := idx.ambiguousLower[lower]; !amb {
			if _, exists := idx.singleByLower[lower]; exists {
				delete(idx.singleByLower, lower)
				if idx.ambiguousLower == nil {
					idx.ambiguousLower = make(map[string]struct{})
				}
				idx.ambiguousLower[lower] = struct{}{}
			} else {
				idx.singleByLower[lower] = tIdx
			}
		}
		return tIdx
	}

	for _, batch := range chunkInts(uniqueIDs, sqlInChunk) {
		if err := func() error {
			rows, err := db.Raw(inboundOwnDisplayTrafficSQL, batch).Rows()
			if err != nil {
				return fmt.Errorf("read own inbound display traffic: %w", err)
			}
			defer rows.Close()
			var id, inboundID int
			var email string
			var up, down, total, expiryTime int64
			dest := []any{&id, &inboundID, &email, &up, &down, &total, &expiryTime}
			for rows.Next() {
				if err := rows.Scan(dest...); err != nil {
					return fmt.Errorf("scan own inbound display traffic: %w", err)
				}
				addCounter(id, inboundID, email, up, down, total, expiryTime)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterate own inbound display traffic: %w", err)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}

	clientToTraffic := make(map[int]int32, len(idx.counters))
	var extraClientTraffic map[int][]int32
	for _, batch := range chunkInts(uniqueIDs, sqlInChunk) {
		if err := func() error {
			rows, err := db.Raw(inboundLinkedDisplayTrafficSQL, batch).Rows()
			if err != nil {
				return fmt.Errorf("read linked inbound display traffic: %w", err)
			}
			defer rows.Close()
			var clientID, id, inboundID int
			var email string
			var up, down, total, expiryTime int64
			dest := []any{&clientID, &id, &inboundID, &email, &up, &down, &total, &expiryTime}
			for rows.Next() {
				if err := rows.Scan(dest...); err != nil {
					return fmt.Errorf("scan linked inbound display traffic: %w", err)
				}
				tIdx := addCounter(id, inboundID, email, up, down, total, expiryTime)
				if tIdx < 0 {
					continue
				}
				if prev, exists := clientToTraffic[clientID]; !exists {
					clientToTraffic[clientID] = tIdx
				} else if prev != tIdx {
					if extraClientTraffic == nil {
						extraClientTraffic = make(map[int][]int32)
					}
					extraClientTraffic[clientID] = append(extraClientTraffic[clientID], tIdx)
				}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterate linked inbound display traffic: %w", err)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}

	if len(idx.counters) == 0 {
		return nil, nil
	}

	// Overlay fresh global counters once per unique exact email instead of once per membership.
	fresh, err := queryFreshGlobalTraffic(db, freshSince)
	if err != nil {
		return nil, fmt.Errorf("check fresh global traffic: %w", err)
	}
	if fresh {
		emails := make([]string, 0, len(idx.counters))
		byExact := make(map[string]int32, len(idx.counters))
		var exactDup map[string][]int32
		for i := range idx.counters {
			email := idx.counters[i].email
			if prev, exists := byExact[email]; !exists {
				byExact[email] = int32(i)
				emails = append(emails, email)
			} else {
				if exactDup == nil {
					exactDup = make(map[string][]int32)
				}
				if len(exactDup[email]) == 0 {
					exactDup[email] = append(exactDup[email], prev)
				}
				exactDup[email] = append(exactDup[email], int32(i))
			}
		}
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			var globals []model.ClientGlobalTraffic
			if err := db.Select("email", "up", "down").Where("email IN ? AND updated_at >= ?", batch, freshSince).Find(&globals).Error; err != nil {
				return nil, fmt.Errorf("read fresh global traffic: %w", err)
			}
			for i := range globals {
				email, up, down := globals[i].Email, globals[i].Up, globals[i].Down
				if dups := exactDup[email]; len(dups) > 0 {
					for _, tIdx := range dups {
						if up > idx.counters[tIdx].up {
							idx.counters[tIdx].up = up
						}
						if down > idx.counters[tIdx].down {
							idx.counters[tIdx].down = down
						}
					}
				} else if tIdx, ok := byExact[email]; ok {
					if up > idx.counters[tIdx].up {
						idx.counters[tIdx].up = up
					}
					if down > idx.counters[tIdx].down {
						idx.counters[tIdx].down = down
					}
				}
			}
		}
	}

	if len(idx.ambiguousLower) > 0 {
		idx.ownPriority0 = make(map[int]map[string]int32)
		idx.linkedPriority1 = make(map[int]map[string]int32)
		for i := range idx.counters {
			c := &idx.counters[i]
			if _, amb := idx.ambiguousLower[c.lowerEmail]; !amb {
				continue
			}
			ibIdx, ok := inboundIdxByID[c.inboundID]
			if !ok {
				continue
			}
			m := idx.ownPriority0[ibIdx]
			if m == nil {
				m = make(map[string]int32)
				idx.ownPriority0[ibIdx] = m
			}
			if prev, exists := m[c.lowerEmail]; !exists || c.id > idx.counters[prev].id {
				m[c.lowerEmail] = int32(i)
			}
		}
	}

	if len(clientToTraffic) == 0 {
		return idx, nil
	}

	wordsPerInbound := (len(idx.counters) + 63) / 64
	if int64(len(uniqueIDs))*int64(wordsPerInbound)*8 <= denseBudget {
		idx.wordsPerInbound = wordsPerInbound
		idx.linkedBits = make([]uint64, len(uniqueIDs)*wordsPerInbound)
	} else {
		idx.linkedSparse = make([]map[int32]struct{}, len(uniqueIDs))
	}

	recordLink := func(ibIdx, inboundID int, tIdx int32) {
		c := &idx.counters[tIdx]
		if c.inboundID == inboundID {
			return
		}
		if len(idx.ambiguousLower) > 0 {
			if _, amb := idx.ambiguousLower[c.lowerEmail]; amb {
				m := idx.linkedPriority1[ibIdx]
				if m == nil {
					m = make(map[string]int32)
					idx.linkedPriority1[ibIdx] = m
				}
				if prev, exists := m[c.lowerEmail]; !exists || c.id > idx.counters[prev].id {
					m[c.lowerEmail] = tIdx
				}
				return
			}
		}
		if idx.linkedBits != nil {
			idx.linkedBits[ibIdx*idx.wordsPerInbound+int(tIdx>>6)] |= uint64(1) << (uint(tIdx) & 63)
		} else {
			m := idx.linkedSparse[ibIdx]
			if m == nil {
				m = make(map[int32]struct{})
				idx.linkedSparse[ibIdx] = m
			}
			m[tIdx] = struct{}{}
		}
	}

	for _, batch := range chunkInts(uniqueIDs, sqlInChunk) {
		if err := func() error {
			rows, err := db.Raw(inboundLinkedMembershipPairsSQL, batch).Rows()
			if err != nil {
				return fmt.Errorf("read inbound membership links: %w", err)
			}
			defer rows.Close()
			var inboundID, clientID int
			dest := []any{&inboundID, &clientID}
			for rows.Next() {
				if err := rows.Scan(dest...); err != nil {
					return fmt.Errorf("scan inbound membership links: %w", err)
				}
				ibIdx, ok := inboundIdxByID[inboundID]
				if !ok {
					continue
				}
				tIdx, ok := clientToTraffic[clientID]
				if !ok {
					continue
				}
				recordLink(ibIdx, inboundID, tIdx)
				if extra := extraClientTraffic[clientID]; len(extra) > 0 {
					for _, extraIdx := range extra {
						recordLink(ibIdx, inboundID, extraIdx)
					}
				}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterate inbound membership links: %w", err)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}

	return idx, nil
}
