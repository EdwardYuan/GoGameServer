// msgid.go 集中定义游戏消息的协议号（号表），并向协议层注册。
package gamepb

import "GoGameServer/src/protocol"

// 协议号契约：客户端与服务端共用同一张号表；语义一经约定不可变更，
// 新消息只能追加新号，不可复用旧号。
const (
	MsgIDAddressBook int32 = 4001 // 示例消息：地址簿
	MsgIDPerson      int32 = 4002 // 示例消息：联系人
)

func init() {
	// 向协议层注册号表：解码端据此把帧里的协议号还原成具体消息类型
	// （见 protocol.RegisterType）。注册失败说明号表冲突（同号或同类型
	// 重复绑定），属于开发期错误，直接致命退出。
	if err := protocol.RegisterType(MsgIDAddressBook, &AddressBook{}); err != nil {
		panic(err)
	}
	if err := protocol.RegisterType(MsgIDPerson, &Person{}); err != nil {
		panic(err)
	}
}
