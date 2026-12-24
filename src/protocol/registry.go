// registry.go 维护客户端消息的协议号与消息类型绑定表。
//
// protobuf 序列化后的字节不自描述，每条消息必须在线上携带协议号来
// 标识类型。框架拥有查表机制，游戏项目通过 RegisterType 注册自己的
// 消息类型（协议号通常从游戏自己的 proto enum 生成）。协议号 0 保留
// 为无效值。
package protocol

import (
	"errors"
	"fmt"
	"reflect"
	"sync"

	"google.golang.org/protobuf/proto"
)

var (
	// ErrInvalidMsgID 表示协议号为 0，0 保留为无效值。
	ErrInvalidMsgID = errors.New("message id must be non-zero")

	// ErrInvalidPrototype 表示注册原型不是有效的消息指针。
	ErrInvalidPrototype = errors.New("prototype must be a non-nil message pointer")
)

var (
	typesMu sync.RWMutex

	// typeByID 协议号到消息指针类型的正向表。
	typeByID = map[int32]reflect.Type{}

	// idByType 消息指针类型到协议号的反向表，与 typeByID 互为镜像。
	idByType = map[reflect.Type]int32{}
)

// RegisterType 注册消息类型与协议号的绑定，编码和解码都会查这张表。
// 同一协议号或同一类型重复注册返回错误，不会覆盖已有绑定。
func RegisterType(id int32, prototype proto.Message) error {
	if id == 0 {
		return ErrInvalidMsgID
	}
	t := reflect.TypeOf(prototype)
	if t == nil || t.Kind() != reflect.Ptr || !prototype.ProtoReflect().IsValid() {
		return ErrInvalidPrototype
	}

	typesMu.Lock()
	defer typesMu.Unlock()
	if _, ok := typeByID[id]; ok {
		return fmt.Errorf("message id %d already registered to %v", id, typeByID[id])
	}
	if _, ok := idByType[t]; ok {
		return fmt.Errorf("message type %v already registered to id %d", t, idByType[t])
	}
	typeByID[id] = t
	idByType[t] = id
	return nil
}

// NewMessageByID 返回协议号对应消息类型的零值实例，用于解码时反序列化。
// 协议号未注册时第二个返回值为 false。
func NewMessageByID(id int32) (proto.Message, bool) {
	typesMu.RLock()
	t, ok := typeByID[id]
	typesMu.RUnlock()
	if !ok {
		return nil, false
	}
	return reflect.New(t.Elem()).Interface().(proto.Message), true
}

// IDOfMessage 返回消息实例所属类型的协议号，用于编码时写固定头。
// 类型未注册或消息为 nil 时第二个返回值为 false。
func IDOfMessage(msg proto.Message) (int32, bool) {
	if msg == nil {
		return 0, false
	}
	typesMu.RLock()
	defer typesMu.RUnlock()
	id, ok := idByType[reflect.TypeOf(msg)]
	return id, ok
}
