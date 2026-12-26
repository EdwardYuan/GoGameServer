package service_game

import (
	"fmt"
	"sync"

	"GoGameServer/src/protocol"
	"GoGameServer/src/service_game/sessionpb"
	"google.golang.org/protobuf/proto"
)

// ClientHandler 处理已解码的客户端消息。返回已注册的消息类型作为响应；
// 返回 nil 或非 nil error 时不回包。处理函数在 Game 的业务循环中同步执行，
// 不应等待依赖该循环处理的事件或执行长时间阻塞操作。
type ClientHandler func(proto.Message) (proto.Message, error)

// PlayerHandler 在 Game 业务循环中运行，上下文仅在调用期间有效。
type PlayerHandler func(PlayerContext, proto.Message) (proto.Message, error)

type clientHandlers struct {
	mu   sync.RWMutex
	byID map[int32]registeredHandler
}

type registeredHandler struct {
	public ClientHandler
	player PlayerHandler
}

// RegisterClientHandler 将业务处理函数注册到当前 Game 实例。业务应在启动前
// 完成注册；重复注册不会覆盖已有处理函数。
func (gs *GameServer) RegisterClientHandler(id int32, handler ClientHandler) error {
	if handler == nil {
		return fmt.Errorf("nil client handler for message id %d", id)
	}
	return gs.registerHandler(id, registeredHandler{public: handler})
}

func (gs *GameServer) RegisterPlayerHandler(id int32, handler PlayerHandler) error {
	if handler == nil {
		return fmt.Errorf("nil player handler for message id %d", id)
	}
	return gs.registerHandler(id, registeredHandler{player: handler})
}

func (gs *GameServer) registerHandler(id int32, handler registeredHandler) error {
	if id == sessionpb.MsgIDLogin || id == sessionpb.MsgIDGetProfile || id == sessionpb.MsgIDSetName {
		return fmt.Errorf("message id %d is reserved for sessions", id)
	}
	if _, ok := protocol.NewMessageByID(id); !ok {
		return fmt.Errorf("client message id %d has no registered protocol type", id)
	}
	handlers := &gs.clientHandlers
	handlers.mu.Lock()
	defer handlers.mu.Unlock()
	if _, exists := handlers.byID[id]; exists {
		return fmt.Errorf("client handler already registered for message id %d", id)
	}
	if handlers.byID == nil {
		handlers.byID = make(map[int32]registeredHandler)
	}
	handlers.byID[id] = handler
	return nil
}

func (h *clientHandlers) lookup(id int32) ClientHandler {
	return h.entry(id).public
}

func (h *clientHandlers) entry(id int32) registeredHandler {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.byID[id]
}
