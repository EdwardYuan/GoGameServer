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

// VerifyIdentity resolves a credential to a stable, nonempty player ID.
// Implementations must honor cancellation and must not call into the Game loop.
type VerifyIdentity func(context.Context, string) (string, error)

type connectionID struct {
	gate string
	id   uint64
}

type playerSession struct {
	id      uint64
	player  string
	agent   *game.Agent
	conn    connectionID
	expires time.Time
}

type playerSessions struct {
	verify    VerifyIdentity
	onExpire  func(string)
	nextID    uint64
	agents    *game.AgentManager
	players   map[string]*playerSession
	connected map[connectionID]*playerSession
	revoked   map[connectionID]time.Time
}

// EnableSessions configures login and final cleanup before Start. onExpire runs
// on the same serial business loop as PlayerHandler.
func (gs *GameServer) EnableSessions(verify VerifyIdentity, onExpire func(string)) error {
	if verify == nil || gs.sessions != nil {
		return fmt.Errorf("session verifier missing or already configured")
	}
	gs.sessions = &playerSessions{
		verify: verify, onExpire: onExpire,
		agents:  game.NewAgentManager(),
		players: make(map[string]*playerSession), connected: make(map[connectionID]*playerSession),
		revoked: make(map[connectionID]time.Time),
	}
	return nil
}

// PlayerContext identifies the authenticated player, independent of the Gate
// connection. Push sends to a currently bound player with sequence zero.
type PlayerContext struct {
	PlayerID  string
	SessionID uint64
	Agent     *game.Agent
	server    *GameServer
	send      func([]byte) error
}

// LookupAgent includes players retained during the reconnect window.
func (c PlayerContext) LookupAgent(playerID string) (*game.Agent, bool) {
	return c.server.sessions.agents.GetAgent(playerID)
}

func (c PlayerContext) Push(playerID string, message proto.Message) error {
	target := c.server.sessions.players[playerID]
	if target == nil || target.conn == (connectionID{}) || !time.Now().Before(target.expires) {
		return fmt.Errorf("player is offline")
	}
	return sendClientMessage(target.conn, 0, message, c.send)
}

func (gs *GameServer) login(conn connectionID, request *sessionpb.Login, send func([]byte) error) proto.Message {
	sessions := gs.sessions
	if _, revoked := sessions.revoked[conn]; revoked {
		return &sessionpb.Rejection{Code: "connection_replaced"}
	}
	if n := len(request.Credential); n == 0 || n > 512 {
		return &sessionpb.Rejection{Code: "invalid_credentials"}
	}
	ctx, cancel := context.WithTimeout(gs.ctx, time.Second)
	defer cancel()
	player, err := sessions.verify(ctx, request.Credential)
	if err != nil || ctx.Err() != nil || player == "" || len(player) > 128 {
		return &sessionpb.Rejection{Code: "invalid_credentials"}
	}
	now := time.Now()
	if current := sessions.connected[conn]; current != nil && current.player != player {
		return &sessionpb.Rejection{Code: "connection_already_bound"}
	}
	session := sessions.players[player]
	if session != nil && !now.Before(session.expires) {
		sessions.expire(session)
		session = nil
	}
	if session == nil {
		if len(sessions.players) >= lib.MaxOnlineClientCount {
			return &sessionpb.Rejection{Code: "session_capacity"}
		}
		sessions.nextID++
		session = &playerSession{id: sessions.nextID, player: player, agent: sessions.agents.CreateAgent(player)}
		sessions.players[player] = session
	} else if old := session.conn; old != (connectionID{}) && old != conn {
		if len(sessions.revoked) >= lib.MaxOnlineClientCount {
			return &sessionpb.Rejection{Code: "session_capacity"}
		}
		// Even if either control message is lost, the old Gate connection
		// reaches its maximum age before its revocation can expire.
		sessions.revoked[old] = now.Add(lib.MaxClientConnectionAge + 2*time.Minute)
		delete(sessions.connected, old)
		lib.LogIfError(closeClient(old, send), "Game close replaced client")
	}
	session.conn = conn
	session.expires = now.Add(sessionIdle)
	sessions.connected[conn] = session
	return &sessionpb.LoginResult{SessionId: session.id, PlayerId: player}
}

func (s *playerSessions) disconnect(conn connectionID, now time.Time) {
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
