package game

import (
	"GoGameServer/network"
	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/lib"
)

const MaxAgent = 10000

// Agent 是单个玩家在游戏核心中的载体：框架（service_game）把解码后
// 的客户端消息作为事件投递到 Recv，由 Run 消费并分发给游戏逻辑。
type Agent struct {
	OpenId    string
	P         *Player
	Recv      chan lib.SeqEvent
	CloseChan chan int
}

// handle 是游戏逻辑入口：按事件的消息类型分发到对应处理函数。
// 这里的类型即游戏契约（src/game/pb），替换游戏项目时改这里。
func (a *Agent) handle(se lib.SeqEvent) {
	switch e := se.Event.(type) {
	case *gamepb.AddressBook:
		// TODO: 游戏自己的业务逻辑（示例契约消息）
		_ = e
	case *gamepb.Person:
		// TODO: 游戏自己的业务逻辑（示例契约消息）
		_ = e
	}
}

// Run 是 agent 的事件循环，直到收到关闭信号退出。
func (a *Agent) Run() {
	for {
		select {
		case se, ok := <-a.Recv:
			if !ok {
				// Recv 被关闭意味着客户端已断开，agent 随之退出
				return
			}
			a.handle(se)
		case <-a.CloseChan:
			return
		}
	}
}

// AgentManager 管理全部玩家的 agent，以玩家 ID 索引。
type AgentManager struct {
	Agents map[int64]*Agent
}

func NewAgentManager() *AgentManager {
	return &AgentManager{
		Agents: make(map[int64]*Agent),
	}
}

func (am *AgentManager) GetAgent(playerId int64) *Agent {
	if am.Agents != nil {
		return am.Agents[playerId]
	}
	return nil
}

func (am *AgentManager) GetPlayer(playerId int64) *Player {
	if am.Agents != nil {
		return am.Agents[playerId].P
	}
	return nil
}

// NewAgent 创建玩家 agent 并初始化事件通道；框架向 Recv 投递事件、
// 向 CloseChan 发送结束信号。
func (am *AgentManager) NewAgent(s *network.Session, playerId int64) *Agent {
	agent := Agent{
		Recv:      make(chan lib.SeqEvent),
		CloseChan: make(chan int),
	}
	am.Agents[playerId] = &agent
	return &agent
}
