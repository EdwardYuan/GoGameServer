// serializer.go 定义协议消息体的序列化抽象和默认序列化策略。
//
// 协议的消息模型固定为 proto.Message，序列化形式只决定消息体在线上的字节
// 表现（protobuf 二进制、JSON 文本或自定义格式）。协议默认使用 protobuf，
// 可以通过 SetDefaultSerializationForm 切换内置形式，或注册自定义实现。
// 收发双方需要使用相同的序列化形式。
package protocol

import (
	"errors"
	"fmt"
	"sync"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// ErrNilSerializer 表示调用方试图注册或设置空的序列化器。
var ErrNilSerializer = errors.New("serializer is nil")

// SerializationForm 表示协议消息体序列化形式的名称。
type SerializationForm string

const (
	// SerializationFormProtobuf 表示使用 protobuf 二进制编码消息体，是默认形式。
	SerializationFormProtobuf SerializationForm = "protobuf"

	// SerializationFormJSON 表示使用 protojson 把消息体编码为 JSON 文本。
	SerializationFormJSON SerializationForm = "json"
)

// Serializer 抽象协议消息体的序列化和反序列化能力。
type Serializer interface {
	// Name 返回序列化形式的名称，用于注册和按名称切换。
	Name() string
	// Marshal 将消息体编码为字节。
	Marshal(proto.Message) ([]byte, error)
	// Unmarshal 将字节解析到目标消息体。
	Unmarshal(data []byte, msg proto.Message) error
}

var (
	_ Serializer = ProtobufSerializer{}
	_ Serializer = JSONSerializer{}
)

// ProtobufSerializer 使用标准 protobuf 序列化协议消息体，是默认序列化形式。
type ProtobufSerializer struct{}

// Name 返回 protobuf 序列化形式的名称。
func (ProtobufSerializer) Name() string {
	return string(SerializationFormProtobuf)
}

// Marshal 使用 protobuf 将消息体编码为二进制字节。
func (ProtobufSerializer) Marshal(msg proto.Message) ([]byte, error) {
	return proto.Marshal(msg)
}

// Unmarshal 使用 protobuf 将二进制字节解析到目标消息体。
func (ProtobufSerializer) Unmarshal(data []byte, msg proto.Message) error {
	return proto.Unmarshal(data, msg)
}

// JSONSerializer 使用 protojson 将协议消息体编码为 JSON 文本。
type JSONSerializer struct{}

// Name 返回 json 序列化形式的名称。
func (JSONSerializer) Name() string {
	return string(SerializationFormJSON)
}

// Marshal 使用 protojson 将消息体编码为 JSON 字节。
func (JSONSerializer) Marshal(msg proto.Message) ([]byte, error) {
	return protojson.Marshal(msg)
}

// Unmarshal 使用 protojson 将 JSON 字节解析到目标消息体，未知字段视为错误。
func (JSONSerializer) Unmarshal(data []byte, msg proto.Message) error {
	return protojson.Unmarshal(data, msg)
}

var (
	serializersMu sync.RWMutex

	// serializers 保存已注册的序列化形式，按 Name 索引，内置 protobuf 和 json。
	serializers = map[string]Serializer{
		string(SerializationFormProtobuf): ProtobufSerializer{},
		string(SerializationFormJSON):     JSONSerializer{},
	}

	// defaultSerializer 是协议当前使用的序列化形式，默认 protobuf。
	defaultSerializer Serializer = ProtobufSerializer{}
)

// RegisterSerializer 注册一个序列化形式，之后可以按名称切换为默认。
// 名称重复时返回错误，不会覆盖已有注册。
func RegisterSerializer(s Serializer) error {
	if s == nil {
		return ErrNilSerializer
	}
	serializersMu.Lock()
	defer serializersMu.Unlock()
	name := s.Name()
	if _, ok := serializers[name]; ok {
		return fmt.Errorf("serializer %q already registered", name)
	}
	serializers[name] = s
	return nil
}

// SerializerByName 返回已注册的指定名称的序列化形式。
func SerializerByName(name string) (Serializer, bool) {
	serializersMu.RLock()
	defer serializersMu.RUnlock()
	s, ok := serializers[name]
	return s, ok
}

// DefaultSerializer 返回协议当前使用的序列化形式。
func DefaultSerializer() Serializer {
	serializersMu.RLock()
	defer serializersMu.RUnlock()
	return defaultSerializer
}

// SetDefaultSerializer 设置协议当前使用的序列化形式。
func SetDefaultSerializer(s Serializer) error {
	if s == nil {
		return ErrNilSerializer
	}
	serializersMu.Lock()
	defaultSerializer = s
	serializersMu.Unlock()
	return nil
}

// SetDefaultSerializationForm 按名称切换协议默认序列化形式。
// 未知名称返回错误，不会改变当前默认形式。
func SetDefaultSerializationForm(form SerializationForm) error {
	s, ok := SerializerByName(string(form))
	if !ok {
		return fmt.Errorf("unsupported serialization form %q", form)
	}
	return SetDefaultSerializer(s)
}

// Marshal 使用当前默认序列化形式编码消息体。
func Marshal(msg proto.Message) ([]byte, error) {
	return DefaultSerializer().Marshal(msg)
}

// Unmarshal 使用当前默认序列化形式解析消息体。
func Unmarshal(data []byte, msg proto.Message) error {
	return DefaultSerializer().Unmarshal(data, msg)
}
