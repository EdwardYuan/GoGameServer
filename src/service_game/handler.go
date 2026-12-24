package service_game

import (
	"GoGameServer/network"
	"GoGameServer/src/game"
	"GoGameServer/src/lib"
	"GoGameServer/src/protocol"
)

type ClientInfo struct{}

type ClientCloseReason int

const (
	ClientCloseNormal ClientCloseReason = iota
	ClientCloseKill
)

// Client 是 GameServer 侧一个客户端连接的会话壳：框架在这里完成帧
// 解码（协议号查表 + 反序列化）并把事件转发给该玩家的 agent，具体
// 游戏逻辑由 agent 承载（见 src/game）。
type Client struct {
	info            ClientInfo
	PlayerSessionId uint64
	account         string
	agent           *game.Agent
	Rev             chan []byte
	closeChan       chan ClientCloseReason
	closed          bool
}

func (gs *GameServer) NewClient(session *network.Session, playerId int64) *Client {
	client := new(Client)
	agent := gs.AgentManager.NewAgent(session, playerId)
	client.agent = agent
	gs.clients[client.PlayerSessionId] = client
	return client
}

func (c *Client) Start() (err error) {
	c.run()
	return
}

// Stop 请求关闭该客户端：run 收到关闭信号后会通知 agent 退出。
func (c *Client) Stop() (err error) {
	c.closeChan <- ClientCloseNormal
	return
}

// run 是客户端消息的处理循环：解码客户端帧后，把消息作为事件投递给
// 该客户端的 agent（游戏逻辑入口）。登录等框架级消息可在此分发，其余
// 一律交给游戏侧处理。
func (c *Client) run() {
	defer close(c.Rev)
	go c.agent.Run()
	for {
		select {
		case data := <-c.Rev:
			seq, evt, err := protocol.ParseEvent(data)
			if err != nil {
				lib.SugarLogger.Errorf("parse client message error: %v", err)
				continue
			}
			if evt == nil {
				lib.SugarLogger.Error("parse client message event is nil")
				continue
			}
			if c.agent != nil {
				select {
				case c.agent.Recv <- lib.SeqEvent{Seq: seq, Event: evt}:
				case <-c.agent.CloseChan:
					// agent 已退出，不再接收事件
					return
				}
			}
		case reason := <-c.closeChan:
			switch reason {
			case ClientCloseNormal:
				// 通知 agent 结束事件循环；agent 可以继续存在等待重连
				c.agent.CloseChan <- 1
				c.closed = true
				return
			}
		}
	}
}
