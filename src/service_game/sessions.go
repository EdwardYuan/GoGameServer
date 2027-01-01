package service_game

import (
	"context"
	"fmt"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/game"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_game/sessionpb"

	"google.golang.org/protobuf/proto"
)

const (
	reconnectWindow = 30 * time.Second
	sessionIdle     = 5 * time.Minute
)

// VerifyIdentity 根据凭证解析出稳定且非空的玩家 ID。
// 实现必须支持并发和上下文取消，凭证无效时返回 ErrInvalidCredentials。
type VerifyIdentity func(context.Context, string) (string, error)

type connectionID struct {
	gate string // 网关名称
	id   uint64 // 连接 ID
}

type playerSession struct {
	loginOrder uint64       // 登录顺序，用于确定登录顺序
	id         uint64       // 玩家 ID
	player     string       // 玩家名称
	agent      *game.Agent  // 玩家代理
	conn       connectionID // 连接 ID
	expires    time.Time    // 过期时间
}

type playerSessions struct {
	pending    map[connectionID]*loginAttempt  // 挂起的登录尝试
	slots      chan struct{}                   // 登录槽位
	loginOrder uint64                          // 登录顺序
	verify     VerifyIdentity                  // 验证身份
	onExpire   func(string)                    // 过期回调
	nextID     uint64                          // 下一个玩家 ID
	agents     *game.AgentManager              // 玩家代理管理器
	players    map[string]*playerSession       // 玩家会话
	connected  map[connectionID]*playerSession // 已连接的玩家会话
	revoked    map[connectionID]time.Time      // 已撤销的连接
}

// EnableSessions 在 Start 前配置登录和最终清理逻辑。
// onExpire 与 PlayerHandler 在同一个串行业务循环中执行。
func (gs *GameServer) EnableSessions(verify VerifyIdentity, onExpire func(string)) error {
	if verify == nil || gs.sessions != nil {
		return fmt.Errorf("session verifier missing or already configured")
	}
	gs.pendingProfiles = make(map[string]*profileJob)
	gs.profileResults = make(chan *profileJob, maxStorageInFlight)
	gs.profileSlots = make(chan struct{}, maxStorageInFlight)
	gs.sessions = &playerSessions{
		pending: make(map[connectionID]*loginAttempt), slots: make(chan struct{}, 64),
		verify: verify, onExpire: onExpire,
		agents:  game.NewAgentManager(),
		players: make(map[string]*playerSession), connected: make(map[connectionID]*playerSession),
		revoked: make(map[connectionID]time.Time),
	}
	return nil
}

// PlayerContext 标识已认证的玩家，与 Gate 连接无关。
// Push 向当前已绑定连接的玩家发送消息，序列号为零。
type PlayerContext struct {
	PlayerID  string             // 玩家 ID
	SessionID uint64             // 会话 ID
	Agent     *game.Agent        // 玩家代理
	server    *GameServer        // 游戏服务器
	send      func([]byte) error // 发送消息
}

// LookupAgent 也能查到断线后仍处于重连窗口内的玩家。
func (c PlayerContext) LookupAgent(playerID string) (*game.Agent, bool) {
	return c.server.sessions.agents.GetAgent(playerID)
}

func (c PlayerContext) Push(playerID string, message proto.Message) error {
	target := c.server.sessions.players[playerID]
	if target == nil || target.conn == (connectionID{}) || !time.Now().Before(target.expires) {
		return fmt.Errorf("player is offline")
	}
	return sendClientMessage(target.conn, 0, message, 0, c.send)
}

func (gs *GameServer) bindPlayer(attempt *loginAttempt, player string) proto.Message {
	if !gs.canAdmitPartition(attempt.ctx) {
		return &sessionpb.Rejection{Code: "ownership_unavailable"}
	}
	conn, send := attempt.conn, attempt.send
	sessions := gs.sessions
	if _, revoked := sessions.revoked[conn]; revoked {
		return &sessionpb.Rejection{Code: "connection_replaced"}
	}
	now := time.Now()
	if current := sessions.connected[conn]; current != nil && current.player != player {
		return &sessionpb.Rejection{Code: "connection_already_bound"}
	}
	session := sessions.players[player]
	if session != nil && session.loginOrder > attempt.order {
		return &sessionpb.Rejection{Code: "connection_replaced"}
	}
	if session != nil && !now.Before(session.expires) {
		sessions.expire(session)
		session = nil
	}
	if session == nil {
		if gs.store != nil && attempt.profile == nil {
			return &sessionpb.Rejection{Code: "storage_busy"}
		}
		if len(sessions.players) >= lib.MaxOnlineClientCount {
			return &sessionpb.Rejection{Code: "session_capacity"}
		}
		sessions.nextID++
		session = &playerSession{id: sessions.nextID, player: player, agent: sessions.agents.CreateAgent(player)}
		if attempt.profile != nil {
			session.agent.Player().Name = attempt.profile.Name
			session.agent.Player().Revision = attempt.profile.Revision
		}
		sessions.players[player] = session
	} else if old := session.conn; old != (connectionID{}) && old != conn {
		if len(sessions.revoked) >= lib.MaxOnlineClientCount {
			return &sessionpb.Rejection{Code: "session_capacity"}
		}
		// 即使任一控制消息丢失，旧 Gate 连接也会在撤销记录过期前达到最长存活时间。
		sessions.revoked[old] = now.Add(lib.MaxClientConnectionAge + 2*time.Minute)
		sessions.cancelLogin(old)
		delete(sessions.connected, old)
		lib.LogIfError(closeClient(old, send), "Game close replaced client")
	}
	session.conn = conn
	session.loginOrder = attempt.order
	session.expires = now.Add(sessionIdle)
	sessions.connected[conn] = session
	return &sessionpb.LoginResult{SessionId: session.id, PlayerId: player}
}

func (s *playerSessions) disconnect(conn connectionID, now time.Time) {
	s.cancelLogin(conn)
	delete(s.revoked, conn)
	if session := s.connected[conn]; session != nil {
		if !now.Before(session.expires) {
			s.expire(session)
			return
		}
		delete(s.connected, conn)
		session.conn = connectionID{}
		session.expires = now.Add(reconnectWindow)
	}
}

func (s *playerSessions) expire(session *playerSession) {
	s.cancelLogin(session.conn)
	delete(s.connected, session.conn)
	delete(s.players, session.player)
	if s.onExpire != nil {
		s.onExpire(session.player)
	}
	s.agents.RemoveAgent(session.player)
}

func (s *playerSessions) sweep(now time.Time) {
	for _, session := range s.players {
		if !now.Before(session.expires) {
			s.expire(session)
		}
	}
	for conn, until := range s.revoked {
		if !now.Before(until) {
			delete(s.revoked, conn)
		}
	}
}

func closeClient(conn connectionID, send func([]byte) error) error {
	packet, err := codec.EncodeMessage(&pb.ProtoInternal{
		Cmd: pb.InternalCloseClient, Dst: conn.gate, SessionId: conn.id,
	})
	if err != nil {
		return err
	}
	return send(packet)
}
