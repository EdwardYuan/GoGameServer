// event.go 事件与线上帧之间的转换入口。
//
// 事件（lib.Event）就是解码后的具体消息实例：序列化形式只决定消息体
// 的字节表现（见 serializer.go），语义上事件始终是 proto.Message。
package protocol

import (
	"fmt"

	"GoGameServer/src/lib"

	"google.golang.org/protobuf/proto"
)

// ParseEvent 把一帧完整客户端消息解码为带序列号的事件，是服务端
// 处理客户端消息的入口（由 service_game 的 handler 调用）。
func ParseEvent(bs []byte) (seq int, e lib.Event, err error) {
	m, err := Decode(bs)
	if err != nil {
		return 0, nil, err
	}
	// 解码出的消息实例本身即事件体，Seq 用于请求-响应配对
	return int(m.Seq), m.Body, nil
}

// GenerateEvent 把事件编码为一帧完整客户端消息，供服务端向客户端
// 发送事件时调用。
func GenerateEvent(seq int, e lib.Event) (bs []byte, err error) {
	m, err := MessageProtoFromEvent(seq, e)
	if err != nil {
		return nil, err
	}
	out, err := m.Encode()
	return out, err
}

// MessageProtoFromEvent 把事件封装为 Message；事件必须是 proto.Message
// 实例——协议层不定义独立的事件类型，直接以消息为事件。
func MessageProtoFromEvent(seq int, e lib.Event) (*Message, error) {
	m, ok := e.(proto.Message)
	if !ok || m == nil {
		return nil, fmt.Errorf("event %T is not a non-nil proto.Message", e)
	}
	return NewMessageProto(int32(seq), m), nil
}
