package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	TCPPrefixSize = 4
	minTCPMessage = 2 + HeaderSize
	// MaxTCPMessageSize 限制内层消息的字节数，不含 TCP 长度前缀。
	// 在服务间帧的 255 KiB 上限内为路由信息预留空间。
	MaxTCPMessageSize = 240 * 1024
)

var ErrTCPMessageLength = errors.New("invalid client TCP message length")

func checkTCPMessageLength(n uint32) error {
	if n < minTCPMessage || n > MaxTCPMessageSize {
		return fmt.Errorf("%w: %d bytes (want %d–%d)", ErrTCPMessageLength, n, minTCPMessage, MaxTCPMessageSize)
	}
	return nil
}

// TCPMessageLength 读取并校验小端长度前缀。
// io.ErrUnexpectedEOF 表示前缀尚未收齐；其他错误表示应拒绝该帧。
func TCPMessageLength(prefix []byte) (int, error) {
	if len(prefix) < TCPPrefixSize {
		return 0, io.ErrUnexpectedEOF
	}
	n := binary.LittleEndian.Uint32(prefix)
	if err := checkTCPMessageLength(n); err != nil {
		return 0, err
	}
	return int(n), nil
}

// EncodeTCPFrame 为 Message.Encode 生成的消息添加客户端 TCP 长度前缀。
func EncodeTCPFrame(message []byte) ([]byte, error) {
	// 先检查长度，再转为 uint32，避免溢出。
	if len(message) > MaxTCPMessageSize {
		return nil, fmt.Errorf("%w: %d bytes exceeds %d", ErrTCPMessageLength, len(message), MaxTCPMessageSize)
	}
	if err := checkTCPMessageLength(uint32(len(message))); err != nil {
		return nil, err
	}
	frame := make([]byte, TCPPrefixSize+len(message))
	binary.LittleEndian.PutUint32(frame, uint32(len(message)))
	copy(frame[TCPPrefixSize:], message)
	return frame, nil
}

// DecodeTCPFrame 返回首条完整消息及该帧的总字节数（含长度前缀）。
// 返回的消息与 data 共用底层数组；出错时不消费任何字节。
func DecodeTCPFrame(data []byte) (message []byte, consumed int, err error) {
	n, err := TCPMessageLength(data)
	if err != nil {
		return nil, 0, err
	}
	end := TCPPrefixSize + n
	if len(data) < end {
		return nil, 0, io.ErrUnexpectedEOF
	}
	return data[TCPPrefixSize:end:end], end, nil
}
