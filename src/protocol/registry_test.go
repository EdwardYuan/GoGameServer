// registry_test.go 验证协议号与消息类型的绑定表。
package protocol

import (
	"errors"
	"testing"

	"GoGameServer/src/pb"
)

// TestRegisterTypeValidation 验证非法协议号和非法原型的注册校验。
func TestRegisterTypeValidation(t *testing.T) {
	if err := RegisterType(0, &pb.Person{}); !errors.Is(err, ErrInvalidMsgID) {
		t.Fatalf("zero id: got %v, want %v", err, ErrInvalidMsgID)
	}
	if err := RegisterType(3001, nil); !errors.Is(err, ErrInvalidPrototype) {
		t.Fatalf("nil prototype: got %v, want %v", err, ErrInvalidPrototype)
	}
	var typedNil *pb.Person
	if err := RegisterType(3001, typedNil); !errors.Is(err, ErrInvalidPrototype) {
		t.Fatalf("typed-nil prototype: got %v, want %v", err, ErrInvalidPrototype)
	}
}

// TestRegisterTypeDuplicate 验证协议号和类型重复注册都报错且不覆盖已有绑定。
func TestRegisterTypeDuplicate(t *testing.T) {
	if err := RegisterType(3001, &pb.Person{}); err != nil {
		if _, ok := IDOfMessage(&pb.Person{}); !ok {
			t.Fatalf("register person: %v", err)
		}
	}

	if err := RegisterType(3002, &pb.Person{}); err == nil {
		t.Fatal("expected duplicate type error")
	}
	if err := RegisterType(3001, &pb.AddressBook{}); err == nil {
		t.Fatal("expected duplicate id error")
	}
	if id, ok := IDOfMessage(&pb.Person{}); !ok || id != 3001 {
		t.Fatalf("person binding changed: id = %d, ok = %v", id, ok)
	}
	if _, ok := IDOfMessage(&pb.AddressBook{}); ok {
		t.Fatal("address book should not be registered")
	}
}

// TestLookupUnregistered 验证未注册协议号和类型的查找失败路径。
func TestLookupUnregistered(t *testing.T) {
	if msg, ok := NewMessageByID(999999); ok || msg != nil {
		t.Fatalf("unregistered id: msg = %v, ok = %v", msg, ok)
	}
	if _, ok := IDOfMessage(nil); ok {
		t.Fatal("nil message should not resolve to an id")
	}
	if _, ok := IDOfMessage(&pb.ProxySync{}); ok {
		t.Fatal("unregistered type should not resolve to an id")
	}
}

// TestNewMessageByID 验证按协议号取出的零值实例可被反序列化。
func TestNewMessageByID(t *testing.T) {
	registerTestType(t)
	msg, ok := NewMessageByID(testMsgID)
	if !ok {
		t.Fatal("expected registered id to resolve")
	}
	if _, ok := msg.(*pb.ProtoInternal); !ok {
		t.Fatalf("got %T, want *pb.ProtoInternal", msg)
	}
}
