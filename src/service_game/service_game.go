package service_game

import (
	"context"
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
	authWorkers     sync.WaitGroup
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}

	stopOnce     sync.Once
	registration *service_common.Registration
}

type proxyRequest struct {
	msg   *pb.ProtoInternal
	send  func([]byte) error
	login *loginResult
}

func NewGameServer(_name string, id int) *GameServer {
	lib.SugarLogger.Info("Service ", _name, " created")
	ctx, cancel := context.WithCancel(context.Background())
	gs := &GameServer{
		ServerCommon: service_common.NewServerCommon(_name, id),
		recvChan:     make(chan proxyRequest, lib.MaxMessageCount),
		ctx:          ctx,
		cancel:       cancel,
	}
	gs.proxy = service_common.NewProxyLink(gs.Name, func(msg *pb.ProtoInternal, send func([]byte) error) {
		if msg.Cmd == pb.InternalAuthResponse || msg.Cmd == pb.InternalProfileResponse || msg.Cmd == pb.InternalRouteFailure {
			gs.rpc.receive(msg)
			return
		}
		gs.enqueue(msg, send)
	})
	return gs
}

func (gs *GameServer) enqueue(msg *pb.ProtoInternal, send func([]byte) error) {
	select {
	case gs.recvChan <- proxyRequest{msg: msg, send: send}:
	default:
		if msg.Cmd == pb.InternalProxyToGame {
			if msg.RequestId != 0 {
				lib.LogIfError(sendRouteFailure(msg, pb.RouteStatus_ROUTE_OVERLOADED, send), "Game overload response")
				return
			}
			lib.LogIfError(closeClient(connectionID{msg.Src, msg.SessionId}, send), "Game overload close client")
		}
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
	if err = gs.configureStorage(); err != nil {
		return err
	}
	if gs.loginService != nil || gs.store != nil {
		if err = gs.rpc.start(gs.Name, config.EtcdUrl, gs.proxy.Send); err != nil {
			return err
		}
	}
	// Game 通过 Proxy 收发消息，不直连 Gate、Login 或 DB。
	if err = gs.proxy.Start(config.ProxyAddr); err != nil {
		return err
	}
	// 与 Proxy 握手成功后再注册；Game 不监听，不公布拨号端口。
	info := service_common.NewServerInfo(int32(gs.Id), gs.Name, "game", config.GameServerAddr, 0)
	if gs.registration, err = service_common.RegisterService(config.EtcdUrl, info); err != nil {
		return err
	}
	gs.done = make(chan struct{})
	go gs.Run()
	return
}

func (gs *GameServer) Stop() {
	gs.stopOnce.Do(func() {
		gs.ServerCommon.Stop()
		gs.cancel()
		gs.registration.Stop()
		if gs.done != nil {
			<-gs.done
		}
		gs.authWorkers.Wait()
		gs.rpc.directory.Stop()
		gs.proxy.Stop()
		for len(gs.recvChan) != 0 {
			<-gs.recvChan
		}
		lib.SugarLogger.Info("Service ", gs.Name, " Stopped.")
	})
}

// Run 处理 ProxyLink 投递的业务消息。
func (gs *GameServer) Run() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	defer close(gs.done)
	if gs.sessions != nil {
		defer func() {
			gs.drainProfiles()
			for conn := range gs.sessions.pending {
				gs.sessions.cancelLogin(conn)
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
		case job := <-gs.profileResults:
			gs.finishProfile(job)
		case now := <-tick.C:
			if gs.sessions != nil {
				gs.sessions.sweep(now)
			}
		case request := <-gs.recvChan:
			if request.login != nil {
				lib.LogIfError(gs.finishLogin(request.login), "Game 提交认证结果失败")
				continue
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
	if request.Src == "" {
		return fmt.Errorf("client request has no source Gate")
	}
	if request.AdmissionExpired() {
		return sendRouteFailure(request, pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED, send)
	}
	message, err := protocol.Decode(request.Data)
	if err != nil {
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
		return fmt.Errorf("client handler %d: %w", message.MsgID, err)
	}
	if response == nil {
		return nil
	}
	return sendClientMessage(conn, message.Seq, response, request.RequestId, send)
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
		Data:      data,
	})
	if err != nil {
		return err
	}
	return send(packet)
}
