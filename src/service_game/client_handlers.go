package service_game

import (
	"fmt"
	"sync"

	"GoGameServer/src/protocol"
	"google.golang.org/protobuf/proto"
)

// ClientHandler 处理已解码的客户端消息。返回已注册的消息类型作为响应；
// 返回 nil 或非 nil error 时不回包。处理函数在 Game 的业务循环中同步执行，
// 不应等待依赖该循环处理的事件或执行长时间阻塞操作。
type ClientHandler func(proto.Message) (proto.Message, error)

type clientHandlers struct {
	mu   sync.RWMutex
	byID map[int32]ClientHandler
}

// RegisterClientHandler 将业务处理函数注册到当前 Game 实例。业务应在启动前
// 完成注册；重复注册不会覆盖已有处理函数。
func (gs *GameServer) RegisterClientHandler(id int32, handler ClientHandler) error {
	if handler == nil {
		return fmt.Errorf("nil client handler for message id %d", id)
	}
	if _, ok := protocol.NewMessageByID(id); !ok {
		return fmt.Errorf("client message id %d has no registered protocol type", id)
	}
	handlers := &gs.clientHandlers
	handlers.mu.Lock()
	defer handlers.mu.Unlock()
	if handlers.byID[id] != nil {
		return fmt.Errorf("client handler already registered for message id %d", id)
	}
	if handlers.byID == nil {
		handlers.byID = make(map[int32]ClientHandler)
	}
	handlers.byID[id] = handler
	return nil
}

func (h *clientHandlers) lookup(id int32) ClientHandler {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.byID[id]
}
