// codec_test.go 验证客户端消息的帧编解码和事件转换全链路。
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

// testMsgID 是测试专用的协议号。注册表是进程级全局状态，类型只在首
// 个用例真正注册，后续用例重复注册会得到已注册错误，只要绑定与预期
// 一致即视为成功。
const testMsgID int32 = 1001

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

// registerTestType 确保 *pb.ProtoInternal 已绑定到 testMsgID。
func registerTestType(t *testing.T) {
	t.Helper()
	if err := RegisterType(testMsgID, &pb.ProtoInternal{}); err != nil {
		if id, ok := IDOfMessage(newTestMessage()); !ok || id != testMsgID {
			t.Fatalf("register test message type: %v", err)
		}
	}
}

// TestEncodeFrameLayout 验证 Encode 输出的帧布局：2 字节头长前缀 + 固
// 定头（协议号、序列号）+ 当前默认序列化形式的消息体。
func TestEncodeFrameLayout(t *testing.T) {
	if err := SetDefaultSerializationForm(SerializationFormProtobuf); err != nil {
		t.Fatal(err)
	}
	defer SetDefaultSerializationForm(SerializationFormProtobuf)
	registerTestType(t)

	want := newTestMessage()
	m := NewMessageProto(7, want)

	out, typeStr, headerLen, bodyLen, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	pbBody, err := proto.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if typeStr != string(proto.MessageName(want)) {
		t.Fatalf("typeStr = %q, want %q", typeStr, proto.MessageName(want))
	}
	if headerLen != HeaderSize {
		t.Fatalf("headerLen = %d, want %d", headerLen, HeaderSize)
	}
	if bodyLen != len(pbBody) {
		t.Fatalf("bodyLen = %d, want %d", bodyLen, len(pbBody))
	}
	if total := 2 + headerLen + bodyLen; total != len(out) {
		t.Fatalf("frame length = %d, want %d", len(out), total)
	}
	if !bytes.Equal(binary.LittleEndian.AppendUint16(nil, HeaderSize), out[:2]) {
		t.Fatalf("header length prefix = %v, want %v", out[:2], HeaderSize)
	}
	if msgID := int32(binary.LittleEndian.Uint32(out[2:6])); msgID != testMsgID {
		t.Fatalf("frame msgID = %d, want %d", msgID, testMsgID)
	}
	if seq := int32(binary.LittleEndian.Uint32(out[6:10])); seq != 7 {
		t.Fatalf("frame seq = %d, want 7", seq)
	}
	if !bytes.Equal(pbBody, out[2+HeaderSize:]) {
		t.Fatal("protobuf body mismatch")
	}

	// 切换到 json 形式：固定头不变，同一条消息得到不同的线上字节。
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
	if !bytes.Equal(out[:10], outJSON[:10]) {
		t.Fatal("fixed header should not change with serialization form")
	}
	if !bytes.Equal(jsonBody, outJSON[2+HeaderSize:]) {
		t.Fatal("json body mismatch")
	}
	if bytes.Equal(jsonBody, pbBody) {
		t.Fatal("json and protobuf bodies should differ")
	}
}

// TestEncodeUnregisteredType 验证未注册类型编码时报错。
func TestEncodeUnregisteredType(t *testing.T) {
	m := NewMessageProto(1, &pb.AddressBook{})
	if _, _, _, _, err := m.Encode(); err == nil {
		t.Fatal("expected unregistered message type error")
	}
}

// TestDecodeFrameChecks 验证 Decode 的帧长度校验错误。
func TestDecodeFrameChecks(t *testing.T) {
	tests := []struct {
		name string
		bs   []byte
		want error
	}{
		{"too short", []byte{0}, ErrTooShort},
		{"header shorter than fixed header", []byte{2, 0, 1, 2}, nil},
		{"header overflow", []byte{10, 0, 1, 2}, ErrHeaderLengthOverflow},
	}
	for _, tt := range tests {
		_, _, _, err := Decode(tt.bs)
		if tt.want == nil {
			if err == nil {
				t.Errorf("%s: expected error, got nil", tt.name)
			}
			continue
		}
		if !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, err, tt.want)
		}
	}
}

// TestDecodeUnknownMsgID 验证未注册协议号解码时报错而不是静默返回空消息。
func TestDecodeUnknownMsgID(t *testing.T) {
	bs := make([]byte, 2+HeaderSize)
	binary.LittleEndian.PutUint16(bs[:2], HeaderSize)
	binary.LittleEndian.PutUint32(bs[2:6], 999999)
	if _, _, _, err := Decode(bs); err == nil {
		t.Fatal("expected unregistered message id error")
	}
}

// TestEncodeDecodeRoundTrip 验证两种序列化形式下 Encode 后 Decode 都能
// 还原协议号、序列号和消息体。
func TestEncodeDecodeRoundTrip(t *testing.T) {
	if err := SetDefaultSerializationForm(SerializationFormProtobuf); err != nil {
		t.Fatal(err)
	}
	defer SetDefaultSerializationForm(SerializationFormProtobuf)
	registerTestType(t)

	want := newTestMessage()
	for _, form := range []SerializationForm{SerializationFormProtobuf, SerializationFormJSON} {
		if err := SetDefaultSerializationForm(form); err != nil {
			t.Fatal(err)
		}
		out, _, _, _, err := NewMessageProto(7, want).Encode()
		if err != nil {
			t.Fatal(err)
		}
		got, headerLen, bodyLen, err := Decode(out)
		if err != nil {
			t.Fatal(err)
		}
		if headerLen != HeaderSize || bodyLen != len(out)-2-HeaderSize {
			t.Fatalf("form %s: headerLen = %d, bodyLen = %d", form, headerLen, bodyLen)
		}
		if got.MsgID != testMsgID || got.Seq != 7 {
			t.Fatalf("form %s: MsgID = %d, Seq = %d, want %d, 7", form, got.MsgID, got.Seq, testMsgID)
		}
		assertEqualProtoInternal(t, want, got.Body.(*pb.ProtoInternal))
	}
}

// TestGenerateEventParseEventRoundTrip 验证事件编解码全链路：这也是
// service_game 处理客户端消息的生产链路。
func TestGenerateEventParseEventRoundTrip(t *testing.T) {
	if err := SetDefaultSerializationForm(SerializationFormProtobuf); err != nil {
		t.Fatal(err)
	}
	defer SetDefaultSerializationForm(SerializationFormProtobuf)
	registerTestType(t)

	want := newTestMessage()
	for _, form := range []SerializationForm{SerializationFormProtobuf, SerializationFormJSON} {
		if err := SetDefaultSerializationForm(form); err != nil {
			t.Fatal(err)
		}
		bs, name, headerLen, bodyLen, err := GenerateEvent(7, want)
		if err != nil {
			t.Fatal(err)
		}
		if headerLen != HeaderSize || bodyLen != len(bs)-2-HeaderSize {
			t.Fatalf("form %s: headerLen = %d, bodyLen = %d", form, headerLen, bodyLen)
		}
		seq, e, typeStr, _, _, err := ParseEvent(bs)
		if err != nil {
			t.Fatal(err)
		}
		if seq != 7 {
			t.Fatalf("form %s: seq = %d, want 7", form, seq)
		}
		if typeStr != name {
			t.Fatalf("form %s: typeStr = %q, name = %q", form, typeStr, name)
		}
		assertEqualProtoInternal(t, want, e.(*pb.ProtoInternal))
	}
}
