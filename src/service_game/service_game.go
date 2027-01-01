package service_game

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/game"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_common"
	"GoGameServer/src/service_game/sessionpb"
	"google.golang.org/protobuf/proto"
)

type GameServer struct {
	*service_common.ServerCommon
	proxy           *service_common.ProxyLink
	recvChan        chan proxyRequest
	clientHandlers  clientHandlers
	sessions        *playerSessions
	loginService    *loginClient
	rpc             serviceRPC
	store           game.PlayerStore
	pendingProfiles map[string]*profileJob
	profileResults  chan *profileJob
	profileSlots    chan struct{}
	authWorkers     sync.WaitGroup
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}

	stopOnce     sync.Once
	businessRPC  bool
	admission    sync.Mutex
	registration *service_common.Registration
	ownership    *service_common.PlayerOwnership
	partition    string
	handoff      *gameHandoff
}

type proxyRequest struct {
	msg     *pb.ProtoInternal
	send    func([]byte) error
	login   *loginResult
	profile *profileJob
	queued  time.Time
}

const gameControlReserve = 64

func NewGameServer(_name string, id int) *GameServer {
	lib.SugarLogger.Info("Service ", _name, " created")
	ctx, cancel := context.WithCancel(context.Background())
	gs := &GameServer{
		ServerCommon: service_common.NewServerCommon(_name, id),
		recvChan:     make(chan proxyRequest, lib.MaxMessageCount+gameControlReserve),
		ctx:          ctx,
		cancel:       cancel,
	}
	gs.proxy = service_common.NewProxyLink(gs.Name, func(msg *pb.ProtoInternal, send func([]byte) error) {
		if msg.Cmd == pb.InternalAuthResponse || msg.Cmd == pb.InternalProfileResponse || msg.Cmd == pb.InternalBusinessResponse || msg.Cmd == pb.InternalRouteFailure {
			gs.rpc.receive(msg)
			return
		}
		gs.enqueue(msg, send)
	})
	return gs
}

func (gs *GameServer) enqueue(msg *pb.ProtoInternal, send func([]byte) error) {
	gs.admission.Lock()
	if gs.Draining() {
		gs.admission.Unlock()
		gs.rejectDuringDrain(msg, send)
		return
	}
	queue := gs.recvChan
	if msg.Cmd == pb.InternalProxyToGame && len(queue) >= lib.MaxMessageCount {
		queue = nil // 保留控制消息和 I/O 完成通知的位置。
	}
	select {
	case queue <- proxyRequest{msg: msg, send: send, queued: time.Now()}:
		gs.admission.Unlock()
	default:
		gs.admission.Unlock()
		if msg.Cmd == pb.InternalProxyToGame {
			gs.Observe(msg, "game_admission", "overloaded", time.Now())
			if msg.RequestId != 0 {
				lib.LogIfError(sendRouteFailure(msg, pb.RouteStatus_ROUTE_OVERLOADED, send), "Game overload response")
				return
			}
			lib.LogIfError(closeClient(connectionID{msg.Src, msg.SessionId}, send), "Game overload close client")
		} else {
			gs.Observe(msg, "game_control_admission", "overloaded", time.Now())
		}
	}
}

func (gs *GameServer) rejectDuringDrain(msg *pb.ProtoInternal, send func([]byte) error) {
	if msg != nil && msg.Cmd == pb.InternalProxyToGame && msg.RequestId != 0 {
		lib.LogIfError(sendRouteFailure(msg, pb.RouteStatus_ROUTE_UNAVAILABLE, send), "Game 停机拒绝请求")
	}
}

func (gs *GameServer) Start() (err error) {
	if err = codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	if err = gs.ServerCommon.Start(); err != nil {
		return err
	}
	lib.SugarLogger.Info("Service ", gs.Name, " Start...")
	defer func() {
		if err != nil {
			gs.Stop()
		}
	}()
	if err = gs.configureLogin(); err != nil {
		return err
	}
	if gs.sessions != nil {
		gs.partition = config.GamePartition
		if gs.partition == "" {
			gs.partition = gs.Name
		}
		gs.ownership, err = service_common.OpenPlayerOwnership(config.EtcdUrl, gs.partition, config.GamePartitions)
		if err != nil {
			return fmt.Errorf("启动玩家归属客户端: %w", err)
		}
	}
	if err = gs.configureStorage(); err != nil {
		return err
	}
	if gs.loginService != nil || gs.store != nil || gs.businessRPC {
		gs.rpc.observer = gs.ServerCommon
		if err = gs.rpc.start(gs.Name, config.EtcdUrl, gs.proxy.Send); err != nil {
			return err
		}
	}
	var processID [16]byte
	if _, err = rand.Read(processID[:]); err != nil {
		return fmt.Errorf("生成 Game 启动标识: %w", err)
	}
	info := service_common.NewServerInfo(int32(gs.Id), gs.Name, "game", config.GameServerAddr, 0)
	info.Partition = gs.partition
	if err = gs.configureHandoff(&info, hex.EncodeToString(processID[:])); err != nil {
		return err
	}
	if gs.registration, err = service_common.RegisterService(config.EtcdUrl, info); err != nil {
		return err
	}
	gs.proxy.SetGameProcessID(processID[:])
	if err = gs.proxy.Start(config.ProxyAddr); err != nil {
		return err
	}
	lib.SugarLogger.Infof("Game 实例=%s 分区=%s 进程标识=%x", gs.Name, gs.partition, processID)
	gs.done = make(chan struct{})
	go gs.Run()
	if gs.handoff != nil {
		gs.authWorkers.Go(gs.runHandoff)
	}
	return
}

func (gs *GameServer) Stop() {
	gs.stopOnce.Do(func() {
		gs.admission.Lock()
		gs.ServerCommon.Stop()
		gs.admission.Unlock()
		gs.cancel()
		if gs.done != nil {
			<-gs.done
		}
		gs.authWorkers.Wait()
		if gs.handoff != nil {
			lib.LogIfError(gs.handoff.client.Close(), "关闭交接客户端")
		}
		if gs.ownership != nil {
			lib.LogIfError(gs.ownership.Close(), "关闭玩家归属客户端")
		}
		gs.rpc.directory.Stop()
		// 停止受理并等待认证协程后，不会再有生产者向业务队列写入。
		for len(gs.recvChan) != 0 {
			request := <-gs.recvChan
			gs.rejectDuringDrain(request.msg, request.send)
		}
		gs.proxy.FlushAndStop()
		gs.registration.Stop()
		lib.SugarLogger.Info("Service ", gs.Name, " Stopped.")
	})
}

func (gs *GameServer) Ready() bool {
	return gs.transportReady() && (gs.handoff == nil || !gs.handoff.standby && gs.handoff.writer.Generation == 0 ||
		time.Now().UnixNano() < gs.handoff.admitUntil.Load())
}

func (gs *GameServer) transportReady() bool {
	return !gs.Draining() && gs.registration.Current() && gs.proxy.Ready() &&
		(gs.loginService == nil || gs.rpc.directory.Candidate("login", gs.loginService.target) != "") &&
		(gs.store == nil || gs.rpc.directory.Candidate("dbserver", config.StorageTarget) != "")
}

func (gs *GameServer) QueueDepth() int { return len(gs.recvChan) }

func (gs *GameServer) serviceName() string {
	if gs.ServerCommon == nil {
		return ""
	}
	return gs.Name
}

// Run 处理 ProxyLink 投递的业务消息。
func (gs *GameServer) Run() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	defer close(gs.done)
	if gs.sessions != nil {
		defer func() {
			gs.drainProfiles()
			for conn, attempt := range gs.sessions.pending {
				gs.sessions.cancelLogin(conn)
				reply := &sessionpb.Rejection{Code: "auth_unavailable"}
				lib.LogIfError(sendClientMessage(conn, attempt.seq, reply, attempt.requestID, attempt.send), "Game 停机取消登录")
			}
			for _, session := range gs.sessions.players {
				gs.sessions.expire(session)
			}
			clear(gs.sessions.revoked)
		}()
	}
	for {
		if gs.ctx.Err() != nil {
			return
		}
		select {
		case <-gs.CloseChan:
			return
		case now := <-tick.C:
			if gs.sessions != nil {
				gs.sessions.sweep(now)
			}
		case drain := <-gs.handoffDrains():
			gs.closePartitionSessions()
			drain <- len(gs.pendingProfiles) == 0
		case request := <-gs.recvChan:
			if gs.Draining() {
				gs.handleDrainRequest(request)
				return
			}
			if request.profile != nil {
				gs.finishProfile(request.profile)
				continue
			}
			if request.login != nil {
				lib.LogIfError(gs.finishLogin(request.login), "Game 提交认证结果失败")
				continue
			}
			if request.msg.Cmd == pb.InternalProxyToGame {
				outcome := "accepted"
				if request.msg.AdmissionExpired() {
					outcome = "deadline"
				}
				gs.Observe(request.msg, "game_queue_wait", outcome, request.queued)
			}
			gs.onMessageReceived(request.msg, request.send)
		}
	}
}

func (gs *GameServer) onMessageReceived(msg *pb.ProtoInternal, send func([]byte) error) {
	switch msg.Cmd {
	case pb.InternalProxyToGame:
		lib.LogIfError(gs.replyToClient(msg, send), "GameServer client message error")
	case pb.InternalClientDisconnected:
		if gs.sessions != nil {
			gs.sessions.disconnect(connectionID{msg.Src, msg.SessionId}, time.Now())
		}
	}
}

func (gs *GameServer) replyToClient(request *pb.ProtoInternal, send func([]byte) error) error {
	started := time.Now()
	if request.Src == "" {
		return fmt.Errorf("client request has no source Gate")
	}
	if request.AdmissionExpired() {
		gs.Observe(request, "game_request", "deadline", started)
		return sendRouteFailure(request, pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED, send)
	}
	if request.LoginPlayer != "" {
		if gs.ownership == nil || request.LoginPartition != gs.partition ||
			len(request.Data) != 0 || request.ClientSeq == 0 || request.RequestId == 0 {
			return sendRouteFailure(request, pb.RouteStatus_ROUTE_UNAVAILABLE, send)
		}
		conn := connectionID{request.Src, request.SessionId}
		response := gs.startLogin(conn, "", request.LoginPlayer, request.ClientSeq, request.RequestId, send)
		if response == nil {
			return nil
		}
		return sendClientMessage(conn, request.ClientSeq, response, request.RequestId, send)
	}
	message, err := protocol.Decode(request.Data)
	if err != nil {
		gs.Observe(request, "game_request", "invalid_frame", started)
		return err
	}
	conn := connectionID{request.Src, request.SessionId}
	handler := gs.clientHandlers.entry(message.MsgID)
	var response proto.Message
	switch {
	case message.MsgID == sessionpb.MsgIDLogin && gs.sessions != nil:
		if message.Seq == 0 {
			return fmt.Errorf("sequence zero is reserved for pushes")
		}
		response = gs.beginLogin(conn, message.Body.(*sessionpb.Login).Credential, message.Seq, request.RequestId, send)
	case handler.player != nil || message.MsgID == sessionpb.MsgIDGetProfile || message.MsgID == sessionpb.MsgIDSetName:
		if message.Seq == 0 {
			return fmt.Errorf("sequence zero is reserved for pushes")
		}
		var session *playerSession
		if gs.sessions != nil {
			session = gs.sessions.connected[conn]
		}
		now := time.Now()
		if session == nil || !now.Before(session.expires) {
			response = &sessionpb.Rejection{Code: "login_required"}
		} else {
			session.expires = now.Add(sessionIdle)
			if handler.player == nil {
				response = gs.beginProfile(session, message.Body, message.Seq, request.RequestId, send)
			} else {
				response, err = handler.player(PlayerContext{
					PlayerID: session.player, SessionID: session.id, Agent: session.agent, server: gs, send: send,
				}, message.Body)
			}
		}
	case handler.public != nil:
		response, err = handler.public(message.Body)
	default:
		return fmt.Errorf("no client handler for message id %d", message.MsgID)
	}
	if err != nil {
		gs.Observe(request, "game_request", "handler_error", started)
		return fmt.Errorf("client handler %d: %w", message.MsgID, err)
	}
	if response == nil {
		gs.Observe(request, "game_request", "accepted", started)
		return nil
	}
	outcome := "ok"
	if _, rejected := response.(*sessionpb.Rejection); rejected {
		outcome = "rejected"
	}
	err = sendClientMessage(conn, message.Seq, response, request.RequestId, send)
	if err != nil {
		outcome = "send_error"
	}
	gs.Observe(request, "game_request", outcome, started)
	return err
}

func sendRouteFailure(request *pb.ProtoInternal, status pb.RouteStatus, send func([]byte) error) error {
	packet, err := codec.EncodeMessage(pb.RouteFailure(request, status))
	if err != nil {
		return err
	}
	return send(packet)
}

func sendClientMessage(conn connectionID, seq int32, response proto.Message, requestID uint64, send func([]byte) error) error {
	if response == nil || !response.ProtoReflect().IsValid() {
		return fmt.Errorf("invalid client response")
	}
	data, err := protocol.NewMessageProto(seq, response).Encode()
	if err != nil {
		return err
	}
	if len(data) > protocol.MaxTCPMessageSize {
		return fmt.Errorf("response exceeds client frame limit")
	}
	packet, err := codec.EncodeMessage(&pb.ProtoInternal{
		Cmd:       pb.InternalGameToProxy,
		Dst:       conn.gate,
		SessionId: conn.id,
		RequestId: requestID,
		ClientSeq: seq,
		Data:      data,
	})
	if err != nil {
		return err
	}
	return send(packet)
}
