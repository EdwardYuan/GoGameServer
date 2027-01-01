package service_db

import (
	"context"
	"database/sql"
	"errors"

	"GoGameServer/src/pb"
)

// checkPlayerWriteAuthority is a read-only snapshot. A write must check again
// while locking the authority row in the same transaction as the mutation.
func (s *mysqlStore) checkPlayerWriteAuthority(ctx context.Context, msg *pb.ProtoInternal, req *pb.ProfileRequest) (bool, error) {
	check := req.GetAuthorityCheck()
	if check.GetGeneration() == 0 || len(msg.GameProcessId) != 16 || msg.Src == "" ||
		check.GetPartition() == "" || len(check.Partition) > 128 || req.PlayerId == "" || len(req.PlayerId) > 128 {
		return false, nil
	}
	var authorized bool
	err := s.db.QueryRowContext(ctx, `
		SELECT TRUE
		FROM player_partition_bindings AS b
		JOIN partition_write_authority AS a ON a.partition_id = b.partition_id
		WHERE b.player_id = ? AND b.partition_id = ?
		  AND a.game_instance = ? AND a.process_id = ? AND a.generation = ?`,
		[]byte(req.PlayerId), []byte(check.Partition), []byte(msg.Src), msg.GameProcessId, check.Generation,
	).Scan(&authorized)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return authorized, err
}

func (s *ServiceDB) runAuthorityCheck(ctx context.Context, j dbJob, req *pb.ProfileRequest) {
	store, ok := s.store.(*mysqlStore)
	if !ok || req.Save || req.Operation != "" || len(req.Payload) != 0 || req.Name != "" || req.ExpectedRevision != 0 {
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
