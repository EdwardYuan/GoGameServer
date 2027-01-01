package service_db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"time"

	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
)

// ErrWriteAuthorityLost means the requested mutation was rejected before writing.
var ErrWriteAuthorityLost = errors.New("已失去写入权")

// WriteAuthority carries DB-verified transport identity and the request's
// partition/generation claim. Its zero value denies authorization.
type WriteAuthority struct {
	partition  string
	generation uint64
	instance   string
	processID  []byte
	metrics    *service_common.ServerCommon
}

func requestWriteAuthority(msg *pb.ProtoInternal, req *pb.ProfileRequest) WriteAuthority {
	claim := req.GetWriteAuthority()
	if claim.GetPartitionOnly() {
		return WriteAuthority{}
	}
	return WriteAuthority{partition: claim.GetPartition(), generation: claim.GetGeneration(), instance: msg.Src, processID: bytes.Clone(msg.GameProcessId)}
}

func (a WriteAuthority) lock(ctx context.Context, tx *sql.Tx) error {
	if a.partition == "" || len(a.partition) > 128 || a.generation == 0 || a.instance == "" || len(a.processID) != 16 {
		return ErrWriteAuthorityLost
	}
	var generation uint64
	var instance string
	var processID []byte
	started := time.Now()
	err := tx.QueryRowContext(ctx, `
		SELECT generation, game_instance, process_id
		FROM partition_write_authority WHERE partition_id = ? FOR SHARE`,
		[]byte(a.partition)).Scan(&generation, &instance, &processID)
	observeStage(a.metrics, "db_authority_lock", started, err)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrWriteAuthorityLost
	}
	if err != nil {
		return err
	}
	if generation != a.generation || instance != a.instance || !bytes.Equal(processID, a.processID) {
		return ErrWriteAuthorityLost
	}
	return nil
}

// LockPlayer takes the authority row, then the player's binding. Call it
// before locking business rows or writing, and keep tx open through commit.
func (a WriteAuthority) LockPlayer(ctx context.Context, tx *sql.Tx, player string) error {
	return a.LockResource(ctx, tx, func(ctx context.Context, tx *sql.Tx) (string, error) {
		var partition string
		started := time.Now()
		err := tx.QueryRowContext(ctx, `
			SELECT partition_id FROM player_partition_bindings
			WHERE player_id = ? FOR SHARE`, []byte(player)).Scan(&partition)
		observeStage(a.metrics, "db_player_binding_lock", started, err)
		return partition, err
	})
}

func observeStage(metrics *service_common.ServerCommon, stage string, started time.Time, err error) {
	outcome := "ok"
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		outcome = "error"
	}
	metrics.Observe(nil, stage, outcome, started)
}

// LockResource takes the authority row first. resolve must read the resource's
// trusted partition from MySQL in tx and lock any mutable binding through
// commit. Resolve must not write or return a client-supplied partition.
func (a WriteAuthority) LockResource(ctx context.Context, tx *sql.Tx, resolve func(context.Context, *sql.Tx) (string, error)) error {
	if err := a.lock(ctx, tx); err != nil {
		return err
	}
	partition, err := resolve(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrWriteAuthorityLost
	}
	if err != nil {
		return err
	}
	if partition != a.partition {
		return ErrWriteAuthorityLost
	}
	return nil
}

// checkPlayerWriteAuthority is a read-only snapshot. A write must check again
// while locking the authority row in the same transaction as the mutation.
func (s *mysqlStore) checkPlayerWriteAuthority(ctx context.Context, msg *pb.ProtoInternal, req *pb.ProfileRequest) (bool, error) {
	check := req.GetAuthorityCheck()
	if check.GetGeneration() == 0 || len(msg.GameProcessId) != 16 || msg.Src == "" ||
		check.GetPartition() == "" || len(check.Partition) > 128 {
		return false, nil
	}
	var authorized bool
	var err error
	if check.PartitionOnly {
		if req.PlayerId != "" {
			return false, nil
		}
		err = s.db.QueryRowContext(ctx, `SELECT TRUE FROM partition_write_authority
			WHERE partition_id = ? AND game_instance = ? AND process_id = ? AND generation = ?`,
			[]byte(check.Partition), []byte(msg.Src), msg.GameProcessId, check.Generation).Scan(&authorized)
	} else {
		if req.PlayerId == "" || len(req.PlayerId) > 128 {
			return false, nil
		}
		err = s.db.QueryRowContext(ctx, `
		SELECT TRUE
		FROM player_partition_bindings AS b
		JOIN partition_write_authority AS a ON a.partition_id = b.partition_id
		WHERE b.player_id = ? AND b.partition_id = ?
		  AND a.game_instance = ? AND a.process_id = ? AND a.generation = ?`,
			[]byte(req.PlayerId), []byte(check.Partition), []byte(msg.Src), msg.GameProcessId, check.Generation,
		).Scan(&authorized)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return authorized, err
}

func (s *ServiceDB) runAuthorityCheck(ctx context.Context, j dbJob, req *pb.ProfileRequest) {
	store, ok := s.store.(*mysqlStore)
	if !ok || req.AuthorityCheck.PartitionOnly && !s.requireWriteAuthority ||
		req.Save || req.Operation != "" || len(req.Payload) != 0 || req.Name != "" || req.ExpectedRevision != 0 || req.WriteAuthority != nil {
		j.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil)
		return
	}
	authorized, err := store.checkPlayerWriteAuthority(ctx, j.msg, req)
	if err != nil {
		status := pb.RouteStatus_ROUTE_UNAVAILABLE
		if errors.Is(err, context.DeadlineExceeded) {
			status = pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED
		}
		j.reply(status, nil)
		return
	}
	j.replyMessage(&pb.ProfileResponse{PlayerId: req.PlayerId, WriteAuthorized: authorized})
}
