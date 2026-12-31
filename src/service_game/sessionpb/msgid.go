package sessionpb

import (
	"GoGameServer/src/protocol"
	"google.golang.org/protobuf/proto"
)

const MsgIDLogin int32 = 4100
const MsgIDLoginResult int32 = 4101
const MsgIDGetProfile int32 = 4103
const MsgIDSetName int32 = 4104

func init() {
	for id, message := range map[int32]proto.Message{
		MsgIDLogin: &Login{}, MsgIDLoginResult: &LoginResult{}, 4102: &Rejection{},
		MsgIDGetProfile: &GetProfile{}, MsgIDSetName: &SetName{}, 4105: &Profile{},
	} {
		if err := protocol.RegisterType(id, message); err != nil {
			panic(err)
		}
	}
}
