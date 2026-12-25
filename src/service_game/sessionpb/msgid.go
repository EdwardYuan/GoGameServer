package sessionpb

import (
	"GoGameServer/src/protocol"
	"google.golang.org/protobuf/proto"
)

const MsgIDLogin int32 = 4100

func init() {
	for id, message := range map[int32]proto.Message{
		MsgIDLogin: &Login{}, 4101: &LoginResult{}, 4102: &Rejection{},
	} {
		if err := protocol.RegisterType(id, message); err != nil {
			panic(err)
		}
	}
}
