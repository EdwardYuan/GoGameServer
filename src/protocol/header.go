// header.go 定义客户端消息帧的固定线上头。
//
// 帧布局（多字节整数一律小端）：
//
//	+----------------+----------------------+--------+
//	| 2B headerLen   | header（>= 8 字节） |  body  |
//	+----------------+----------------------+--------+
//
// header 的前 8 字节是固定头：[0:4] MsgID int32 协议号，[4:8] Seq
// int32 请求序列号。headerLen 大于 8 的扩展字节目前未定义，解码时跳
// 过；帧由传输层按整帧投递，body 即剩余字节。
package protocol

import "encoding/binary"

// HeaderSize 是固定头的线上字节数。
const HeaderSize = 8

// Header 是客户端消息的固定线上头，由框架拥有、对游戏项目冻结。
type Header struct {
	// MsgID 标识消息类型，协议号与消息类型的绑定见 RegisterType。
	MsgID int32
	// Seq 是请求序列号，用于请求-响应配对。
	Seq int32
}

// marshal 把头编码为 HeaderSize 字节小端二进制。
func (h Header) marshal() []byte {
	b := make([]byte, HeaderSize)
	binary.LittleEndian.PutUint32(b[0:4], uint32(h.MsgID))
	binary.LittleEndian.PutUint32(b[4:8], uint32(h.Seq))
	return b
}

// parseHeader 从 HeaderSize 字节小端二进制解析固定头。
func parseHeader(b []byte) Header {
	return Header{
		MsgID: int32(binary.LittleEndian.Uint32(b[0:4])),
		Seq:   int32(binary.LittleEndian.Uint32(b[4:8])),
	}
}
