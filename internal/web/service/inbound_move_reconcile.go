package service

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

var ErrStaleInboundMovePoll = errors.New("inbound move changed while polling node traffic")

type NodeMovePollStamp struct {
	nodeID     int
	generation uint64
	jobs       []nodeMovePollVersion
}

type nodeMovePollVersion struct {
	ID          int64
	Phase       string
	PendingStep string
}

// ReadNodeMovePollStamp records the active moves and newest historical epoch
// before fetching a snapshot. The traffic writer compares it before adoption.
func ReadNodeMovePollStamp(ctx context.Context, nodeID int) (NodeMovePollStamp, error) {
	return readNodeMovePollStamp(database.GetDB().WithContext(ctx), nodeID)
}

func readNodeMovePollStamp(db *gorm.DB, nodeID int) (NodeMovePollStamp, error) {
	stamp := NodeMovePollStamp{nodeID: nodeID, generation: database.ConnectionGeneration()}
	forNode := db.Model(&model.InboundMoveJob{}).
		Where("(source_node_id = ? OR destination_node_id = ?)", nodeID, nodeID)
	latest := forNode.Session(&gorm.Session{}).Select("MAX(id)")
	err := forNode.Select("id, phase, pending_step").
		Where("(active_inbound_id IS NOT NULL OR id = (?))", latest).
		Order("id").Scan(&stamp.jobs).Error
	return stamp, err
}

// ReserveInboundMove orders admission behind all earlier pushes on the affected
// nodes. The committed database reservation fences work after the turns release.
func (s *InboundService) ReserveInboundMove(ctx context.Context, plan inboundmove.Plan) (model.InboundMoveJob, error) {
	if plan.SourceNodeID == plan.DestinationNodeID || plan.SourceNodeID < 0 || plan.DestinationNodeID < 0 {
		return model.InboundMoveJob{}, inboundmove.ErrInvalidPlan
	}
	end, ok := BeginDatabaseWork()
	if !ok {
		return model.InboundMoveJob{}, ErrDatabaseRestoring
	}
	defer end()
	for _, id := range []int{min(plan.SourceNodeID, plan.DestinationNodeID), max(plan.SourceNodeID, plan.DestinationNodeID)} {
		if id <= 0 {
			continue
		}
		turn := reserveNodeConfigTurn(id, 0, nodeInboundMoveAdmission)
		defer turn.release()
		if !turn.wait(ctx) {
			return model.InboundMoveJob{}, ctx.Err()
		}
	}
	var job model.InboundMoveJob
	err := submitTrafficWrite(func() error {
		var err error
		job, err = inboundmove.Reserve(ctx, database.GetDB(), plan)
		return err
	})
	return job, err
}

type nodeMoveListener struct {
	port     int
	protocol model.Protocol
	listen   string
}

type nodeMoveFences struct {
	inbounds  map[int]struct{}
	tags      map[string]struct{}
	listeners map[nodeMoveListener]struct{}
}

func readNodeMoveFences(db *gorm.DB, nodeID int) (nodeMoveFences, error) {
	var rows []struct {
		InboundID  int
		CurrentTag string
		JobTag     string
		Port       int
		Protocol   model.Protocol
		Listen     string
	}
	err := db.Table("inbound_move_jobs AS job").
		Select("job.inbound_id, job.inbound_tag AS job_tag, ib.tag AS current_tag, ib.port, ib.protocol, ib.listen").
		Joins("LEFT JOIN inbounds AS ib ON ib.id = job.inbound_id").
		Where("job.active_inbound_id IS NOT NULL AND (job.source_node_id = ? OR job.destination_node_id = ?)", nodeID, nodeID).
		Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return nodeMoveFences{}, err
	}
	fences := nodeMoveFences{
		inbounds:  make(map[int]struct{}, len(rows)),
		tags:      make(map[string]struct{}, len(rows)*2),
		listeners: make(map[nodeMoveListener]struct{}, len(rows)),
	}
	prefix := model.NodeTagPrefix(nodeID)
	for _, row := range rows {
		if row.JobTag == "" && row.CurrentTag == "" {
			return nodeMoveFences{}, inboundmove.ErrIdentityMismatch
		}
		fences.inbounds[row.InboundID] = struct{}{}
		for _, tag := range []string{row.JobTag, row.CurrentTag} {
			if tag != "" {
				fences.tags[tag] = struct{}{}
				if unprefixed, ok := strings.CutPrefix(tag, prefix); ok {
					fences.tags[unprefixed] = struct{}{}
				} else {
					fences.tags[prefix+tag] = struct{}{}
				}
			}
		}
		if row.Port > 0 {
			fences.listeners[nodeMoveListener{row.Port, row.Protocol, strings.TrimSpace(row.Listen)}] = struct{}{}
		}
	}
	return fences, nil
}

// withHeld protects inbounds the node has not taken the same way as moving ones.
func (f nodeMoveFences) withHeld(held map[int]struct{}) nodeMoveFences {
	if len(held) == 0 {
		return f
	}
	protected := maps.Clone(held)
	maps.Copy(protected, f.inbounds)
	f.inbounds = protected
	return f
}

func (f nodeMoveFences) protectsRemote(ib runtime.RemoteInboundOption) bool {
	return f.protects(ib.Tag, ib.Port, ib.Protocol, ib.Listen)
}

func (f nodeMoveFences) protects(tag string, port int, protocol model.Protocol, listen string) bool {
	_, byTag := f.tags[tag]
	_, byListener := f.listeners[nodeMoveListener{port, protocol, strings.TrimSpace(listen)}]
	return byTag || byListener
}

func (f nodeMoveFences) protectsInbound(ib *model.Inbound) bool {
	_, byID := f.inbounds[ib.Id]
	return byID || f.protects(ib.Tag, ib.Port, ib.Protocol, ib.Listen)
}

func (f nodeMoveFences) clientEmails(db *gorm.DB) (map[string]struct{}, error) {
	if len(f.inbounds) == 0 {
		return nil, nil
	}
	var emails []string
	if err := f.clientMemberships(db).Distinct("client.email").Pluck("client.email", &emails).Error; err != nil {
		return nil, err
	}
	result := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		result[strings.ToLower(email)] = struct{}{}
	}
	return result, nil
}

// reservedByMoves lists the inbounds that are being moved. A move compares what it reserved at each step, so what
// the panel changes there on its own waits for it, though not for one that is stuck.
func reservedByMoves(db *gorm.DB) (map[int]struct{}, error) {
	ids, err := inboundmove.ReservedSince(db, time.Now().Add(-heldInboundIsStuckAfter).UnixMilli())
	moving := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		moving[id] = struct{}{}
	}
	return moving, err
}

// clientsOfMoves lists the clients of those inbounds in lower case.
func clientsOfMoves(db *gorm.DB) (map[string]struct{}, error) {
	moving, err := reservedByMoves(db)
	if err != nil {
		return nil, err
	}
	return nodeMoveFences{inbounds: moving}.clientEmails(db)
}

// withoutClientsOfMoves leaves out the rows whose lifecycle has to wait for a move.
func withoutClientsOfMoves[T any](db *gorm.DB, rows []T, email func(T) string) ([]T, error) {
	if len(rows) == 0 {
		return rows, nil
	}
	moving, err := clientsOfMoves(db)
	if err != nil || len(moving) == 0 {
		return rows, err
	}
	return slices.DeleteFunc(rows, func(row T) bool {
		_, waits := moving[strings.ToLower(email(row))]
		return waits
	}), nil
}

func (f nodeMoveFences) clientMemberships(db *gorm.DB) *gorm.DB {
	return db.Table("client_inbounds AS membership").
		Joins("JOIN clients AS client ON client.id = membership.client_id").
		Where("membership.inbound_id IN ?", slices.Collect(maps.Keys(f.inbounds)))
}

// Without central ownership, a fenced remote copy is either disabled staging
// or the previous source waiting for cleanup. It cannot feed ordinary adoption
// or establish a baseline. Keep aliases of the still-owned source pollable.
func (f nodeMoveFences) filterSnapshot(snap *runtime.TrafficSnapshot, central []model.Inbound, byTag map[string]*model.Inbound) *runtime.TrafficSnapshot {
	owned := make(map[nodeMoveListener]struct{})
	for _, row := range central {
		if _, ok := f.inbounds[row.Id]; ok {
			owned[nodeMoveListener{row.Port, row.Protocol, strings.TrimSpace(row.Listen)}] = struct{}{}
		}
	}
	out := *snap
	out.Inbounds = make([]*model.Inbound, 0, len(snap.Inbounds))
	for _, ib := range snap.Inbounds {
		if ib == nil || !f.protects(ib.Tag, ib.Port, ib.Protocol, ib.Listen) {
			out.Inbounds = append(out.Inbounds, ib)
			continue
		}
		if row := byTag[ib.Tag]; row != nil {
			if _, ok := f.inbounds[row.Id]; ok {
				out.Inbounds = append(out.Inbounds, ib)
			}
			continue
		}
		if _, ok := owned[nodeMoveListener{ib.Port, ib.Protocol, strings.TrimSpace(ib.Listen)}]; ok {
			out.Inbounds = append(out.Inbounds, ib)
		}
	}
	return &out
}
