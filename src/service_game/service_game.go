package service_game

import (
	"strconv"
	"sync"

	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/game"
	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_common"
	"google.golang.org/protobuf/proto"
)

type GameServer struct {
	*service_common.ServerCommon
	proxy        *service_common.ProxyLink
	recvChan     chan proxyRequest
	clients      map[uint64]*Client // 将 Gate 会话 ID 映射到玩家。
	clientsMu    sync.RWMutex
	AgentManager *game.AgentManager

	stopOnce sync.Once
}

type proxyRequest struct {
	msg  *pb.ProtoInternal
	send func([]byte) error
}

func NewGameServer(_name string, id int) *GameServer {
	lib.SugarLogger.Info("Service ", _name, " created")
	gs := &GameServer{
		ServerCommon: service_common.NewServerCommon(_name, id),
		recvChan:     make(chan proxyRequest, lib.MaxMessageCount),
		clients:      make(map[uint64]*Client, lib.MaxOnlineClientCount),
		AgentManager: game.NewAgentManager(),
	}
	gs.proxy = service_common.NewProxyLink(gs.Name, func(msg *pb.ProtoInternal, send func([]byte) error) {
		select {
		case gs.recvChan <- proxyRequest{msg: msg, send: send}:
		default:
			// 不让业务队列阻塞内部消息读取，包括心跳响应。
			lib.SugarLogger.Warn("GameServer receive queue full; dropping Proxy message")
		}
	})
	return gs
}

func (gs *GameServer) Start() (err error) {
	if err = codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	if err = gs.ServerCommon.Start(); err != nil {
		return err
	}
	lib.SugarLogger.Info("Service ", gs.Name, " Start...")
	// Game 通过 Proxy 收发消息，不直连 Gate 或 DB。
	if err = gs.proxy.Start(config.ProxyAddr); err != nil {
		return err
	}
	// 与 Proxy 握手成功后，再向 etcd 注册。
	if err = gs.registerService(); err != nil {
		gs.proxy.Stop()
		return err
	}
	go gs.Run()
	return
}

func (gs *GameServer) registerService() error {
	port, err := strconv.Atoi(config.GameServerPort)
	if err != nil {
		return err
	}
	info := service_common.NewServerInfo(int32(gs.Id), gs.Name, "game", lib.GetLocalIP(lib.IPv4), int32(port))
	return service_common.RegisterService(config.EtcdUrl, info)
}

func (gs *GameServer) Stop() {
	gs.stopOnce.Do(func() {
		gs.ServerCommon.Stop()
		gs.proxy.Stop()
		lib.SugarLogger.Info("Service ", gs.Name, " Stopped.")
	})
}

// Run 处理 ProxyLink 投递的业务消息。
func (gs *GameServer) Run() {
	for {
		select {
		case <-gs.CloseChan:
			gs.Stop()
			return
		case request := <-gs.recvChan:
			gs.onMessageReceived(request.msg, request.send)
		}
	}
}

// onMessageReceived 分别处理无状态客户端回显和旧的玩家会话命令。
func (gs *GameServer) onMessageReceived(msg *pb.ProtoInternal, send func([]byte) error) {
	protoMessage := &pb.ProtoInternal{}
	switch msg.Cmd {
	case pb.InternalProxyToGame:
		lib.LogIfError(gs.replyToClient(msg, send), "GameServer client message error")
	case pb.CMD_INTERNAL_PLAYER_LOGIN:
		// 待办：从消息中读取玩家 ID 并创建会话。
		client := gs.NewClient(nil, 0)
		err := proto.Unmarshal(msg.Data, protoMessage)
		lib.LogIfError(err, "Unmarshal Message error")
		gs.clientsMu.Lock()
		gs.clients[msg.SessionId] = client
		gs.clientsMu.Unlock()
		select {
		case client.Rev <- protoMessage.Data:
			err = client.Start()
			lib.LogIfError(err, "start client error")
		default:
			lib.SugarLogger.Errorf("Player login unmarshal message error %v", err)
		}
	case pb.CMD_INTERNAL_PLAYER_LOGOUT:
		gs.clientsMu.RLock()
		client := gs.clients[msg.SessionId]
		gs.clientsMu.RUnlock()
		if client != nil {
			// 待办：补充玩家登出的清理逻辑。
			err := client.Stop()
			lib.LogIfError(err, "client stop error")
			go func() {
				if client.closed {
					gs.clientsMu.Lock()
					delete(gs.clients, msg.SessionId)
					gs.clientsMu.Unlock()
				}
			}()
		}
	case pb.CMD_INTERNAL_PLAYER_TO_GAME_MESSAGE:
		gs.clientsMu.RLock()
		client := gs.clients[msg.SessionId]
		gs.clientsMu.RUnlock()
		if client != nil {
			err := proto.Unmarshal(msg.Data, protoMessage)
			lib.LogIfError(err, "Unmarshal Message error")
			select {
			case client.Rev <- protoMessage.Data:
				lib.Logger.Info("message received.\n")
			default:
				lib.SugarLogger.Errorf("Player to GameServer message error %v", err)
			}
		}
	}
}

func (gs *GameServer) replyToClient(request *pb.ProtoInternal, send func([]byte) error) error {
	message, err := protocol.Decode(request.Data)
	if err != nil {
		return err
	}
	if message.MsgID != gamepb.MsgIDPerson || request.Src == "" {
		return nil
	}
	// 校验通过后原样回显，保留序号和消息体；会话由 Gate 管理。
	packet, err := codec.EncodeMessage(&pb.ProtoInternal{
		Cmd:       pb.InternalGameToProxy,
		Dst:       request.Src,
		SessionId: request.SessionId,
		Data:      request.Data,
	})
	if err != nil {
		return err
	}
	return send(packet)
}
