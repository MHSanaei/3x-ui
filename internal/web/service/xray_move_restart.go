package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	stats "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// RestartXrayAfterInboundMove is an optional local restart after ownership and cleanup are verified.
// Its durable intent prevents an unconfirmed restart from being retried blindly.
func (s *XrayService) RestartXrayAfterInboundMove(ctx context.Context, operationID string, epoch int64) error {
	end, ok := BeginDatabaseWork()
	if !ok {
		return ErrDatabaseRestoring
	}
	defer end()
	previous := currentXrayProcess()
	if previous == nil || !previous.IsRunning() {
		return ErrXrayNotRunning
	}
	db := database.GetDB()
	job, err := inboundmove.BeginPostMoveRestart(ctx, db, operationID, epoch)
	if err != nil {
		return err
	}

	logger.Infof("inbound move Xray restart: operation_id=%s epoch=%d inbound_id=%d result=started", job.OperationID, job.Epoch, job.InboundID)
	restartErr := s.restartXrayFrom(false, XrayOriginInboundMoveCompleted, "", true)
	current := currentXrayProcess()
	if restartErr == nil {
		if current == nil || current == previous || previous.IsRunning() {
			restartErr = errors.New("Xray replacement was not verified")
		} else {
			restartErr = verifyPostMoveCore(context.WithoutCancel(ctx), current)
		}
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	recordErr := inboundmove.FinishPostMoveRestart(finishCtx, db, job.OperationID, job.Epoch, restartErr == nil)
	result := "succeeded"
	if recordErr != nil {
		result = "uncertain"
	} else if restartErr != nil {
		result = "failed"
	}
	logger.Infof("inbound move Xray restart: operation_id=%s epoch=%d inbound_id=%d result=%s", job.OperationID, job.Epoch, job.InboundID, result)
	if recordErr != nil {
		recordErr = fmt.Errorf("record post-move Xray restart result: %w", recordErr)
	}
	return errors.Join(restartErr, recordErr)
}

func verifyPostMoveCore(ctx context.Context, process *xray.Process) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var api xray.XrayAPI
	if err := api.Init(process.GetAPIPort()); err != nil {
		return err
	}
	defer api.Close()
	ready, err := (*api.StatsServiceClient).GetSysStats(ctx, &stats.SysStatsRequest{}, grpc.WaitForReady(true))
	if err != nil {
		return fmt.Errorf("verify restarted Xray API: %w", err)
	}
	if ready == nil || currentXrayProcess() != process || !process.IsRunning() {
		return errors.New("Xray process changed before restart verification")
	}
	return nil
}
