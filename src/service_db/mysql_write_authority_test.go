package service_db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/game"
	"GoGameServer/src/pb"
	"google.golang.org/protobuf/proto"
)

func TestMySQLWriteAuthority(t *testing.T) {
	dsn := newMySQLTestDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := migrateMySQL(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	db := openMySQLMigrationTestDB(t, dsn)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO partition_write_authority VALUES ('west', 1, 'game_1', 'old-process-0001', 'init');
		INSERT INTO player_partition_bindings VALUES ('alice', 'west');`); err != nil {
		t.Fatal(err)
	}
	store := &mysqlStore{db: db}
	server := NewServiceDB("dbserver_1", 1)
	server.store = store
	server.requireWriteAuthority = true

	old := &pb.ProtoInternal{Src: "game_1", GameProcessId: []byte("old-process-0001")}
	next := &pb.ProtoInternal{Src: "game_1", GameProcessId: []byte("new-process-0002")}
	req := &pb.ProfileRequest{PlayerId: "alice", Save: true, Name: "before",
		WriteAuthority: &pb.WriteAuthorityCheck{Partition: "west", Generation: 1}}

	// Old write has already acquired authority and mutated the profile, but
	// hasn't committed. The transition cannot obtain the exclusive row lock.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := requestWriteAuthority(old, req).LockPlayer(ctx, tx, req.PlayerId); err != nil {
		t.Fatal(err)
	}
	if _, err := updateProfile(ctx, tx, []byte(req.PlayerId), 0, req.Name); err != nil {
		t.Fatal(err)
	}
	transition, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer transition.Rollback()
	var generation uint64
	err = transition.QueryRowContext(ctx, `
		SELECT generation FROM partition_write_authority WHERE partition_id = 'west' FOR UPDATE NOWAIT`,
	).Scan(&generation)
	if mysqlErrorNumber(err) != 3572 {
		t.Fatalf("预期授权行仍被旧事务锁定：%v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Queue old requests before the transition, then drain them while it
	// holds the exclusive authority lock.
	server.done, server.runCtx = make(chan struct{}), ctx
	queued := &pb.ProfileRequest{PlayerId: "alice", Save: true, Name: "stale", ExpectedRevision: 1,
		WriteAuthority: req.WriteAuthority}
	data, err := proto.Marshal(queued)
	if err != nil {
		t.Fatal(err)
	}
	replies := make(chan pb.RouteStatus, 2)
	for id := uint64(1); id <= 2; id++ {
		server.receive(&pb.ProtoInternal{
			Cmd: pb.InternalProfileRequest, Src: old.Src, GameProcessId: old.GameProcessId, Dst: server.Name,
			RequestId: id, Data: data, DeadlineUnixMilli: time.Now().Add(10 * time.Second).UnixMilli(),
		}, func(packet []byte) error {
			frame, _, err := codec.DecodeFrame(packet)
			if err != nil {
				return err
			}
			var reply pb.ProtoInternal
			if err := codec.Unmarshal(frame.Body, &reply); err != nil {
				return err
			}
			replies <- reply.Status
			return nil
		})
	}
	if _, err := transition.ExecContext(ctx, `
		UPDATE partition_write_authority SET generation = 2, process_id = 'new-process-0002', operation_id = 'transfer'
		WHERE partition_id = 'west' AND generation = 1`); err != nil {
		t.Fatal(err)
	}
	close(server.queue)
	go server.Run()
	select {
	case reply := <-replies:
		t.Fatalf("交接尚未提交，旧请求不应完成：%s", reply)
	case <-time.After(100 * time.Millisecond):
	}
	if err := transition.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-server.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if len(replies) != 2 {
		t.Fatalf("预期两个排空回复，实际 %d", len(replies))
	}
	for range 2 {
		if status := <-replies; status != pb.RouteStatus_ROUTE_WRITE_AUTHORITY_LOST {
			t.Fatalf("旧排队请求应被拒绝：%s", status)
		}
	}
	if got, err := store.Load(ctx, "alice"); err != nil || got != (game.Profile{Name: "before", Revision: 1}) {
		t.Fatalf("交接后应可读到最后提交：%+v, %v", got, err)
	}
	if _, err := server.saveProfile(ctx, old, queued); !errors.Is(err, ErrWriteAuthorityLost) {
		t.Fatalf("旧进程迟到写入应被拒绝：%v", err)
	}
	queued.WriteAuthority = nil
	if _, err := server.saveProfile(ctx, next, queued); !errors.Is(err, ErrWriteAuthorityLost) {
		t.Fatalf("无代次的存档写入应被拒绝：%v", err)
	}
	queued.WriteAuthority = &pb.WriteAuthorityCheck{Partition: "west", Generation: 2}
	queued.Name = "after"
	if got, err := server.saveProfile(ctx, next, queued); err != nil || got != (game.Profile{Name: "after", Revision: 2}) {
		t.Fatalf("新进程应能保存：%+v, %v", got, err)
	}

	domainTx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer domainTx.Rollback()
	if err := requestWriteAuthority(next, queued).LockResource(ctx, domainTx, func(ctx context.Context, tx *sql.Tx) (string, error) {
		var partition string
		err := tx.QueryRowContext(ctx, `
			SELECT partition_id FROM player_partition_bindings WHERE player_id = 'alice' FOR SHARE`,
		).Scan(&partition)
		return partition, err
	}); err != nil {
		t.Fatalf("领域事务校验失败：%v", err)
	}
}
