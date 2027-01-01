package service_db

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"GoGameServer/src/service_common"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestMySQLHandoff(t *testing.T) {
	endpoint := os.Getenv("GOGAMESERVER_TEST_ETCD_ENDPOINT")
	if endpoint == "" {
		t.Skip("需要独立的 etcd 测试实例")
	}
	dsn := newMySQLTestDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := migrateMySQL(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	db := openMySQLMigrationTestDB(t, dsn)
	cli, err := service_common.OpenHandoffClient(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	c := &HandoffController{db: db, etcd: cli}
	partition := "handoff-test"
	for _, prefix := range []string{"partition-handoff-operations/", "partition-handoff-drained/", "partition-handoff-ready/"} {
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			client, err := service_common.OpenHandoffClient(endpoint)
			if err == nil {
				defer client.Close()
				_, _ = client.Delete(cleanup, prefix+partition+"/", clientv3.WithPrefix())
				_, _ = client.Delete(cleanup, service_common.HandoffKey(partition))
			}
		})
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO partition_write_authority
		VALUES (?, 1, 'game_1', UNHEX('00000000000000000000000000000001'), 'init')`, partition); err != nil {
		t.Fatal(err)
	}
	register := func(instance, process string, generation uint64) service_common.GameWriter {
		t.Helper()
		writer := service_common.GameWriter{Instance: instance, Process: process, Generation: generation}
		info, err := service_common.MarshalServerInfo(&service_common.ServerInfo{
			Name: instance, Type: "game", Partition: partition, Standby: true, Writer: writer,
		})
		if err != nil {
			t.Fatal(err)
		}
		lease, err := cli.Grant(ctx, 30)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.Put(ctx, service_common.ServiceKey(instance), info, clientv3.WithLease(lease.ID)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, _ = cli.Revoke(cleanup, lease.ID)
		})
		return writer
	}
	ready := func(writer service_common.GameWriter, id string) {
		t.Helper()
		lease, err := cli.Grant(ctx, 5)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.Put(ctx, service_common.HandoffReadyKey(partition, writer), id, clientv3.WithLease(lease.ID)); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(id string, generation uint64) HandoffStatus {
		t.Helper()
		for ctx.Err() == nil {
			status, err := c.Status(ctx, partition, id)
			if err == nil && status.MySQLWriter.Generation == generation {
				return status
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("未达到预期代次")
		return HandoffStatus{}
	}
	next := register("game_2", "00000000000000000000000000000002", 2)
	other := register("game_3", "00000000000000000000000000000003", 2)
	firstCtx, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	first := make(chan error, 1)
	go func() { first <- c.Start(firstCtx, partition, "planned", 1, next, time.Minute) }()
	state := wait("planned", 1).Operation
	if err := c.Start(ctx, partition, "competing", 1, other, time.Second); err == nil {
		t.Fatal("并发操作未被拒绝")
	}
	if _, err := cli.Put(ctx, service_common.HandoffDrainedKey(partition, state.ID), state.Old.Process); err != nil {
		t.Fatal(err)
	}
	if got := wait("planned", 2); got.Operation.Phase != service_common.HandoffPaused || got.MySQLWriter != next {
		t.Fatalf("代次提交后仍应暂停：%+v", got)
	}
	stopFirst()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("预期发布前命令中断：%v", err)
	}
	// Even a readiness record under the correct process key must identify
	// the current operation, and the CLI cannot publish without it.
	ready(next, "stale")
	var directory service_common.Directory
	if err := directory.Start(endpoint); err != nil {
		t.Fatal(err)
	}
	defer directory.Stop()
	short, stop := context.WithTimeout(ctx, 350*time.Millisecond)
	err = c.Resume(short, partition, "planned")
	stop()
	if !errors.Is(err, context.DeadlineExceeded) || directory.GameForPartition(partition) != "" {
		t.Fatalf("无有效目标确认仍应暂停：%v", err)
	}
	ready(next, "planned")
	var callers sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		callers.Go(func() { results <- c.Resume(ctx, partition, "planned") })
	}
	callers.Wait()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Start(ctx, partition, "planned", 1, next, time.Minute); err != nil {
		t.Fatal(err)
	}
	if directory.GameForPartition(partition) != next.Instance {
		t.Fatal("只应路由到已确认的目标进程")
	}
	if _, err := cli.Delete(ctx, service_common.HandoffReadyKey(partition, next)); err != nil {
		t.Fatal(err)
	}
	if directory.GameForPartition(partition) != "" {
		t.Fatal("目标失去就绪记录后仍可路由")
	}

	fallback := register("game_4", "00000000000000000000000000000004", 3)
	second := make(chan error, 1)
	go func() { second <- c.Start(ctx, partition, "timeout", 2, fallback, 100*time.Millisecond) }()
	wait("timeout", 3)
	ready(fallback, "timeout")
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if directory.GameForPartition(partition) != fallback.Instance {
		t.Fatal("旧 Game 无响应时仍应能切换到已就绪的新进程")
	}

	unavailable := register("game_5", "00000000000000000000000000000005", 4)
	interrupted, stopInterrupted := context.WithCancel(ctx)
	defer stopInterrupted()
	third := make(chan error, 1)
	go func() { third <- c.Start(interrupted, partition, "unavailable", 3, unavailable, time.Millisecond) }()
	wait("unavailable", 4)
	stopInterrupted()
	if err := <-third; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	replacement := register("game_6", "00000000000000000000000000000006", 5)
	fourth := make(chan error, 1)
	go func() { fourth <- c.Start(ctx, partition, "replacement", 4, replacement, time.Millisecond) }()
	wait("replacement", 5)
	if err := c.Resume(ctx, partition, "unavailable"); err == nil {
		t.Fatal("被替代的操作不能重新发布")
	}
	ready(replacement, "replacement")
	if err := <-fourth; err != nil {
		t.Fatal(err)
	}
	if directory.GameForPartition(partition) != replacement.Instance {
		t.Fatal("只能发布更高代次替代者的路由")
	}
}
