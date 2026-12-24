// serializer_test.go 验证 protocol 包的序列化形式注册、切换和消息编解码行为。
package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"GoGameServer/src/pb"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// fakeSerializer 是用于测试的自定义序列化形式，只记录调用并返回固定字节。
type fakeSerializer struct {
	name            string
	marshalCalled   bool
	unmarshalCalled bool
}

func (f *fakeSerializer) Name() string {
	return f.name
}

func (f *fakeSerializer) Marshal(proto.Message) ([]byte, error) {
	f.marshalCalled = true
	return []byte("fake-data"), nil
}

func (f *fakeSerializer) Unmarshal(data []byte, msg proto.Message) error {
	f.unmarshalCalled = true
	return nil
}

func newTestMessage() *pb.ProtoInternal {
	return &pb.ProtoInternal{
		Cmd:       pb.InternalGateToProxy,
		Dst:       "game-1",
		SessionId: 42,
		Data:      []byte("payload"),
	}
}

func assertEqualProtoInternal(t *testing.T, want, got *pb.ProtoInternal) {
	t.Helper()
	if got.Cmd != want.Cmd || got.Dst != want.Dst || got.SessionId != want.SessionId || !bytes.Equal(got.Data, want.Data) {
		t.Fatalf("message mismatch: want %+v, got %+v", want, got)
	}
}

// TestDefaultSerializerIsProtobuf 验证协议默认使用 protobuf 序列化形式。
func TestDefaultSerializerIsProtobuf(t *testing.T) {
	if got := DefaultSerializer().Name(); got != string(SerializationFormProtobuf) {
		t.Fatalf("default serializer = %q, want %q", got, SerializationFormProtobuf)
	}
}

// TestProtobufMarshalUnmarshalRoundTrip 验证默认序列化形式能完整还原消息体。
func TestProtobufMarshalUnmarshalRoundTrip(t *testing.T) {
	want := newTestMessage()

	data, err := Marshal(want)
	if err != nil {
		t.Fatal(err)
	}

	got := &pb.ProtoInternal{}
	if err := Unmarshal(data, got); err != nil {
		t.Fatal(err)
	}
	assertEqualProtoInternal(t, want, got)
}

// TestJSONSerializerRoundTrip 验证内置 json 序列化形式能完整还原消息体。
func TestJSONSerializerRoundTrip(t *testing.T) {
	serializer := JSONSerializer{}
	want := newTestMessage()

	data, err := serializer.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}

	got := &pb.ProtoInternal{}
	if err := serializer.Unmarshal(data, got); err != nil {
		t.Fatal(err)
	}
	assertEqualProtoInternal(t, want, got)
}

// TestMessageEncodeUsesDefaultSerializer 验证 Encode 使用当前默认序列化形式编码消息体。
func TestMessageEncodeUsesDefaultSerializer(t *testing.T) {
	// 测试结束后恢复默认形式，避免影响其他测试。
	if err := SetDefaultSerializationForm(SerializationFormProtobuf); err != nil {
		t.Fatal(err)
	}
	defer SetDefaultSerializationForm(SerializationFormProtobuf)

	want := newTestMessage()
	m := NewMessageProto(7, want)

	// protobuf 形式：帧头为 2 字节 0，消息体是 proto.Marshal 的结果。
	out, _, headerLen, bodyLen, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	pbBody, err := proto.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if headerLen != 0 {
		t.Fatalf("headerLen = %d, want 0", headerLen)
	}
	if bodyLen != len(pbBody) {
		t.Fatalf("bodyLen = %d, want %d", bodyLen, len(pbBody))
	}
	if !bytes.Equal(binary.LittleEndian.AppendUint16(nil, 0), out[:2]) {
		t.Fatalf("header length prefix = %v, want [0 0]", out[:2])
	}
	if !bytes.Equal(pbBody, out[2:]) {
		t.Fatalf("protobuf body mismatch")
	}

	// 切换到 json 形式：同一条消息得到不同的线上字节，但也能完整还原。
	if err := SetDefaultSerializationForm(SerializationFormJSON); err != nil {
		t.Fatal(err)
	}
	outJSON, _, _, _, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	jsonBody, err := protojson.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(jsonBody, outJSON[2:]) {
		t.Fatalf("json body mismatch")
	}
	if bytes.Equal(jsonBody, pbBody) {
		t.Fatalf("json and protobuf bodies should differ")
	}

	got := &pb.ProtoInternal{}
	if err := Unmarshal(outJSON[2:], got); err != nil {
		t.Fatal(err)
	}
	assertEqualProtoInternal(t, want, got)
}

// TestDecodeFrameChecks 验证 Decode 的帧长度校验错误。
func TestDecodeFrameChecks(t *testing.T) {
	tests := []struct {
		name string
		bs   []byte
		want error
	}{
		{"too short", []byte{0}, ErrTooShort},
		{"header overflow", []byte{10, 0, 1, 2}, ErrHeaderLengthOverflow},
	}
	for _, tt := range tests {
		if _, _, _, err := Decode(tt.bs); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, err, tt.want)
		}
	}
}

// TestDecodeReportsUnknownMessageType 验证无法解析消息类型时 Decode 显式报错。
func TestDecodeReportsUnknownMessageType(t *testing.T) {
	// 头部类型解析尚未启用，无法解析出消息类型时不应静默返回空消息。
	if _, _, _, err := Decode([]byte{0, 0}); err == nil {
		t.Fatal("expected unsupported message type error")
	}
}

// TestRegisterSerializer 验证自定义序列化形式的注册和按名称切换。
func TestRegisterSerializer(t *testing.T) {
	if err := SetDefaultSerializationForm(SerializationFormProtobuf); err != nil {
		t.Fatal(err)
	}
	defer SetDefaultSerializationForm(SerializationFormProtobuf)

	fake := &fakeSerializer{name: "fake"}
	if err := RegisterSerializer(fake); err != nil {
		t.Fatal(err)
	}
	if err := SetDefaultSerializationForm(SerializationForm("fake")); err != nil {
		t.Fatal(err)
	}

	data, err := Marshal(newTestMessage())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "fake-data" || !fake.marshalCalled {
		t.Fatalf("custom serializer was not used for marshal, got %q", data)
	}
	if err := Unmarshal(data, &pb.ProtoInternal{}); err != nil {
		t.Fatal(err)
	}
	if !fake.unmarshalCalled {
		t.Fatal("custom serializer was not used for unmarshal")
	}
}

// TestRegisterSerializerDuplicate 验证名称重复时注册返回错误。
func TestRegisterSerializerDuplicate(t *testing.T) {
	// protobuf 是内置形式，重复注册必须失败。
	if err := RegisterSerializer(ProtobufSerializer{}); err == nil {
		t.Fatal("expected duplicate serializer error")
	}
}

// TestSetDefaultSerializerNil 验证设置空序列化器报错且不影响当前默认。
func TestSetDefaultSerializerNil(t *testing.T) {
	before := DefaultSerializer()
	if err := SetDefaultSerializer(nil); !errors.Is(err, ErrNilSerializer) {
		t.Fatalf("got %v, want %v", err, ErrNilSerializer)
	}
	if DefaultSerializer() != before {
		t.Fatal("nil serializer should not replace the default")
	}
	if err := RegisterSerializer(nil); !errors.Is(err, ErrNilSerializer) {
		t.Fatalf("got %v, want %v", err, ErrNilSerializer)
	}
}

// TestSetDefaultSerializationFormUnknown 验证未知形式报错且不影响当前默认。
func TestSetDefaultSerializationFormUnknown(t *testing.T) {
	before := DefaultSerializer()
	if err := SetDefaultSerializationForm(SerializationForm("unknown")); err == nil {
		t.Fatal("expected unsupported serialization form error")
	}
	if DefaultSerializer() != before {
		t.Fatal("unknown form should not replace the default")
	}
}

// TestSerializerByName 验证内置形式的名称查找。
func TestSerializerByName(t *testing.T) {
	for _, name := range []string{string(SerializationFormProtobuf), string(SerializationFormJSON)} {
		if _, ok := SerializerByName(name); !ok {
			t.Errorf("builtin serializer %q not found", name)
		}
	}
	if _, ok := SerializerByName("missing"); ok {
		t.Error("expected lookup of missing serializer to fail")
	}
}
