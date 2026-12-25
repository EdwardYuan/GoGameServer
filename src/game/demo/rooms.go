package demo

import (
	"context"
	"fmt"
	"slices"

	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/lib"
	"GoGameServer/src/service_game"
	"GoGameServer/src/service_game/sessionpb"
	"google.golang.org/protobuf/proto"
)

type room struct {
	state gamepb.RoomSnapshot
}

// Each room is owned by the Game business loop. Join, change, snapshots and
// session expiry all run on that executor, including when two clients race.
type rooms struct {
	byID     map[string]*room
	byPlayer map[string]*room
}

func verifyLocalPlayer(_ context.Context, credential string) (string, error) {
	switch credential {
	case "local-alice":
		return "alice", nil
	case "local-bob":
		return "bob", nil
	default:
		return "", fmt.Errorf("unknown local credential")
	}
}

func RegisterRooms(server *service_game.GameServer, verify service_game.VerifyIdentity) error {
	r := &rooms{byID: make(map[string]*room), byPlayer: make(map[string]*room)}
	if err := server.EnableSessions(verify, r.removePlayer); err != nil {
		return err
	}
	for id, handler := range map[int32]service_game.PlayerHandler{
		gamepb.MsgIDJoinRoom: r.join, gamepb.MsgIDChangeRoom: r.change, gamepb.MsgIDGetRoom: r.snapshot,
	} {
		if err := server.RegisterPlayerHandler(id, handler); err != nil {
			return err
		}
	}
	return nil
}

func (r *rooms) join(ctx service_game.PlayerContext, body proto.Message) (proto.Message, error) {
	id := body.(*gamepb.JoinRoom).RoomId
	if len(id) == 0 || len(id) > 64 {
		return &sessionpb.Rejection{Code: "invalid_room"}, nil
	}
	if current := r.byPlayer[ctx.PlayerID]; current != nil {
		if current.state.RoomId == id {
			return &current.state, nil
		}
		return &sessionpb.Rejection{Code: "already_in_room"}, nil
	}
	target := r.byID[id]
	if target == nil {
		target = &room{state: gamepb.RoomSnapshot{RoomId: id}}
		r.byID[id] = target
	}
	if len(target.state.Players) >= 2 {
		return &sessionpb.Rejection{Code: "room_full"}, nil
	}
	target.state.Players = append(target.state.Players, ctx.PlayerID)
	r.byPlayer[ctx.PlayerID] = target
	return target.updated(ctx), nil
}

func (r *rooms) change(ctx service_game.PlayerContext, body proto.Message) (proto.Message, error) {
	target := r.byPlayer[ctx.PlayerID]
	if target == nil {
		return &sessionpb.Rejection{Code: "not_in_room"}, nil
	}
	target.state.Value = body.(*gamepb.ChangeRoom).Value
	return target.updated(ctx), nil
}

func (r *rooms) snapshot(ctx service_game.PlayerContext, _ proto.Message) (proto.Message, error) {
	target := r.byPlayer[ctx.PlayerID]
	if target == nil {
		return &sessionpb.Rejection{Code: "not_in_room"}, nil
	}
	return &target.state, nil
}

func (r *rooms) removePlayer(player string) {
	target := r.byPlayer[player]
	if target == nil {
		return
	}
	delete(r.byPlayer, player)
	target.state.Players = slices.DeleteFunc(target.state.Players, func(id string) bool { return id == player })
	target.state.Revision++
	if len(target.state.Players) == 0 {
		delete(r.byID, target.state.RoomId)
	}
}

func (r *room) updated(ctx service_game.PlayerContext) *gamepb.RoomSnapshot {
	r.state.Revision++
	for _, player := range r.state.Players {
		if player != ctx.PlayerID {
			lib.LogIfError(ctx.Push(player, &r.state), "Room peer update")
		}
	}
	return &r.state
}
