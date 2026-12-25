package demo

import (
	"testing"

	gamepb "GoGameServer/src/game/pb"
	"google.golang.org/protobuf/proto"
)

func TestListContacts(t *testing.T) {
	book := &gamepb.AddressBook{People: []*gamepb.Person{
		{Name: "甲", Id: 1, Email: "a@example.com"},
		{Name: "乙", Id: 2, Email: "b@example.com"},
	}}
	original := proto.Clone(book)
	got, err := listContacts(book)
	if err != nil {
		t.Fatal(err)
	}
	want := &gamepb.AddressBook{People: []*gamepb.Person{
		{Name: "甲", Id: 1},
		{Name: "乙", Id: 2},
	}}
	if !proto.Equal(got, want) || !proto.Equal(book, original) {
		t.Fatalf("got %v, input after handler: %v", got, book)
	}
}
