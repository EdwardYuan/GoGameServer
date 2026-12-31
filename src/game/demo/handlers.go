// Package demo 提供本地示例业务。
package demo

import (
	"context"

	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/service_game"
	"google.golang.org/protobuf/proto"
)

// Register 将两个示例业务接入 Game 服务。
func Register(server *service_game.GameServer) error {
	if err := server.RegisterClientHandler(gamepb.MsgIDPerson, echoPerson); err != nil {
		return err
	}
	if err := server.RegisterClientHandler(gamepb.MsgIDAddressBook, listContacts); err != nil {
		return err
	}
	return nil
}

// VerifyLocalPlayer 校验本地演示使用的固定凭证。
func VerifyLocalPlayer(_ context.Context, credential string) (string, error) {
	switch credential {
	case "local-alice":
		return "alice", nil
	case "local-bob":
		return "bob", nil
	default:
		return "", service_game.ErrInvalidCredentials
	}
}

func echoPerson(body proto.Message) (proto.Message, error) {
	return body, nil
}

// listContacts 将地址簿简化为姓名和 ID 列表，检验业务可以生成新的响应。
func listContacts(body proto.Message) (proto.Message, error) {
	book := body.(*gamepb.AddressBook)
	result := &gamepb.AddressBook{}
	for _, person := range book.GetPeople() {
		result.People = append(result.People, &gamepb.Person{
			Name: person.GetName(),
			Id:   person.GetId(),
		})
	}
	return result, nil
}
