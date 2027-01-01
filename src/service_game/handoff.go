package service_game

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"time"

	"GoGameServer/src/config"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"

	clientv3 "go.etcd.io/etcd/client/v3"
)

type gameHandoff struct {
	client     *clientv3.Client          // Etcd 客户端
	writer     service_common.GameWriter // 游戏写入器
	standby    bool                      // 是否待命
	admitUntil atomic.Int64              // 可接纳分区的时间
	drain      chan chan bool            // 通道
}

func (gs *GameServer) configureHandoff(info *service_common.ServerInfo, process string) error {
	switch os.Getenv("GGS_GAME_HANDOFF_STANDBY") {
	case "", "0":
	case "1":
		info.Standby = true
	default:
		return errors.New("GGS_GAME_HANDOFF_STANDBY 必须为 0 或 1")
	}
	if storage, ok := gs.store.(*storageClient); ok && storage.generation != 0 {
		info.Writer = service_common.GameWriter{Instance: gs.Name, Process: process, Generation: storage.generation}
	}
	if info.Standby && info.Writer.Generation == 0 {
		return errors.New("待命 Game 需要配置 DB 存储、分区和写入代次")
	}
	if gs.sessions == nil {
		return nil
	}
	client, err := service_common.OpenHandoffClient(config.EtcdUrl)
	if err != nil {
		return err
	}
	gs.handoff = &gameHandoff{client: client, writer: info.Writer, standby: info.Standby, drain: make(chan chan bool)}
	return nil
}

func (gs *GameServer) canAdmitPartition(ctx context.Context) bool {
	h := gs.handoff
	if h == nil {
		return true
	}
	if h.writer.Generation != 0 && time.Now().UnixNano() >= h.admitUntil.Load() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	state, rev, err := service_common.ReadHandoff(ctx, h.client, service_common.HandoffKey(gs.partition))
	if err != nil {
		return false
	}
	if rev == 0 {
		return !h.standby
	}
	return state.Partition == gs.partition && state.Phase == service_common.HandoffPublished && state.Target == h.writer
}

func (gs *GameServer) handoffDrains() <-chan chan bool {
	if gs.handoff == nil {
		return nil
	}
	return gs.handoff.drain
}

func (gs *GameServer) closePartitionSessions() {
	for conn := range gs.sessions.pending {
		gs.sessions.cancelLogin(conn)
		lib.LogIfError(closeClient(conn, gs.proxy.Send), "关闭摘流中的登录连接")
	}
	for _, player := range gs.sessions.players {
		if player.conn != (connectionID{}) {
			lib.LogIfError(closeClient(player.conn, gs.proxy.Send), "关闭已摘流的玩家连接")
		}
		gs.sessions.expire(player)
	}
}

func (gs *GameServer) runHandoff() {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	var lease clientv3.LeaseID
	defer func() {
		if lease != 0 {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, _ = gs.handoff.client.Revoke(ctx, lease)
		}
	}()
	for {
		ctx, cancel := context.WithTimeout(gs.ctx, 750*time.Millisecond)
		gs.refreshHandoff(ctx, &lease)
		cancel()
		select {
		case <-gs.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (gs *GameServer) refreshHandoff(ctx context.Context, lease *clientv3.LeaseID) {
	h := gs.handoff
	key := service_common.HandoffKey(gs.partition)
	state, rev, err := service_common.ReadHandoff(ctx, h.client, key)
	if err != nil {
		h.admitUntil.Store(0)
		return
	}
	if rev != 0 && (state.Partition != gs.partition || state.Target != h.writer) {
		h.admitUntil.Store(0)
		if h.drainSessions(ctx) && state.Phase == service_common.HandoffPaused && state.Old == h.writer {
			_, _ = h.client.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(key), "=", rev),
				clientv3.Compare(clientv3.Version(service_common.HandoffDrainedKey(gs.partition, state.ID)), "=", 0)).
				Then(clientv3.OpPut(service_common.HandoffDrainedKey(gs.partition, state.ID), h.writer.Process)).Commit()
		}
		return
	}
	storage, ok := gs.store.(*storageClient)
	if !ok || h.writer.Generation == 0 || !gs.transportReady() || (rev == 0 && h.standby) {
		h.admitUntil.Store(0)
		h.revokeReady(ctx, lease)
		return
	}
	response, err := storage.exchange(ctx, &pb.ProfileRequest{AuthorityCheck: &pb.WriteAuthorityCheck{
		Partition: gs.partition, Generation: h.writer.Generation, PartitionOnly: true,
	}})
	if err != nil || !response.WriteAuthorized || !gs.transportReady() {
		h.admitUntil.Store(0)
		h.revokeReady(ctx, lease)
		if err == nil && !response.WriteAuthorized && (rev == 0 || state.Phase == service_common.HandoffPublished) {
			h.drainSessions(ctx)
		}
		return
	}
	if rev != 0 {
		if *lease != 0 {
			if _, err := h.client.KeepAliveOnce(ctx, *lease); err != nil {
				*lease = 0
			}
		}
		if *lease == 0 {
			grant, err := h.client.Grant(ctx, 2)
			if err != nil {
				return
			}
			*lease = grant.ID
		}
		readyKey := service_common.HandoffReadyKey(gs.partition, h.writer)
		result, err := h.client.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(key), "=", rev)).
			Then(clientv3.OpPut(readyKey, state.ID, clientv3.WithLease(*lease))).Commit()
		if err != nil || !result.Succeeded {
			return
		}
	}
	h.admitUntil.Store(time.Now().Add(1500 * time.Millisecond).UnixNano())
}

func (h *gameHandoff) drainSessions(ctx context.Context) bool {
	ack := make(chan bool, 1)
	select {
	case h.drain <- ack:
	case <-ctx.Done():
		return false
	}
	select {
	case drained := <-ack:
		return drained
	case <-ctx.Done():
		return false
	}
}

func (h *gameHandoff) revokeReady(ctx context.Context, lease *clientv3.LeaseID) {
	if *lease != 0 {
		_, _ = h.client.Revoke(ctx, *lease)
		*lease = 0
	}
}
