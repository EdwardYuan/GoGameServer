// codec.go 实现客户端消息的内存表示和线上帧的编解码。
//
// 消息类型在线上以协议号标识，协议号与消息类型的绑定由游戏项目通
// 过 RegisterType 注册（见 registry.go）；帧布局见 header.go；消息体
// 序列化形式见 serializer.go，默认 protobuf。
package protocol

import (
	"GoGameServer/src/lib"
	"encoding/binary"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"
)

// Message 是一条客户端消息的内存表示：MsgID 是协议号，Seq 是请求
// 序列号，Body 是解码后的消息体。
type Message struct {
	MsgID int32
	Seq   int32
	Body  proto.Message
}

// Type 返回消息体的 protobuf 全名（proto 包名.消息名）。
func (m *Message) Type() string {
	return string(proto.MessageName(m.Body))
}

func NewMessageProto(seq int32, pm proto.Message) *Message {
	return &Message{
		Seq:  seq,
		Body: pm,
	}
}

var (
	ErrTooShort             = errors.New("bad message")
	ErrHeaderLengthOverflow = errors.New("header length overflow")
)

// Decode 把一帧完整客户端消息解码为 Message。
//
// 消息类型按固定头里的协议号从注册表解析，消息体用当前默认序列化
// 形式反序列化。协议号未注册、头部不完整或反序列化失败都返回错误。
func Decode(bs []byte) (*Message, error) {
	header, offset, err := decodeHeader(bs)
	if err != nil {
		return nil, err
	}
	pm, ok := NewMessageByID(header.MsgID)
	if !ok {
		return nil, fmt.Errorf("message id %d not registered for decoding, see RegisterType", header.MsgID)
	}
	if err := Unmarshal(bs[offset:], pm); err != nil {
		lib.SugarLogger.Warnf("Unmarshal failed for message id %d", header.MsgID)
		return nil, err
	}
	return &Message{MsgID: header.MsgID, Seq: header.Seq, Body: pm}, nil
}

// DecodeHeader 读取客户端消息的固定头，不解码消息体。
func DecodeHeader(bs []byte) (Header, error) {
	header, _, err := decodeHeader(bs)
	return header, err
}

func decodeHeader(bs []byte) (Header, int, error) {
	totalLen := len(bs)
	if totalLen < 2 {
		return Header{}, 0, ErrTooShort
	}
	headerLen := int(binary.LittleEndian.Uint16(bs[:2]))
	if headerLen < HeaderSize {
		return Header{}, 0, fmt.Errorf("header length %d is shorter than fixed header size %d", headerLen, HeaderSize)
	}
	if 2+headerLen > totalLen {
		return Header{}, 0, ErrHeaderLengthOverflow
	}
	// 固定头之后的扩展头字节目前未定义，整体跳过。
	return parseHeader(bs[2 : 2+HeaderSize]), 2 + headerLen, nil
}

// Encode 把 Message 编码为一帧完整客户端消息。
//
// 协议号由注册表按消息体类型解析，不使用 Message.MsgID 字段：该字
// 段由 Decode 填充，仅供读取方使用。消息类型未注册时报错。
func (m *Message) Encode() (out []byte, err error) {
	msgID, ok := IDOfMessage(m.Body)
	if !ok {
		err = fmt.Errorf("message type %q not registered for encoding, see RegisterType", m.Type())
		return
	}

	// 消息体序列化交给当前默认序列化形式处理，默认 protobuf。
	bodySlice, err := Marshal(m.Body)
	if err != nil {
		return
	}

	headerSlice := Header{MsgID: msgID, Seq: m.Seq}.marshal()
	out = make([]byte, 2+len(headerSlice)+len(bodySlice))
	binary.LittleEndian.PutUint16(out[0:2], uint16(len(headerSlice)))
	copy(out[2:2+len(headerSlice)], headerSlice)
	copy(out[2+len(headerSlice):2+len(headerSlice)+len(bodySlice)], bodySlice)
	return
}
