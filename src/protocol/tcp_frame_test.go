package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestTCPFrameSplitAndCoalesced(t *testing.T) {
	inner := []byte{8, 0, 0xa2, 0x0f, 0, 0, 7, 0, 0, 0, 0x10, 42}
	frame, err := EncodeTCPFrame(inner)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frame, append([]byte{12, 0, 0, 0}, inner...)) {
		t.Fatalf("unexpected wire layout: %x", frame)
	}
	for split := range len(frame) {
		got, consumed, err := DecodeTCPFrame(frame[:split])
		if !errors.Is(err, io.ErrUnexpectedEOF) || got != nil || consumed != 0 {
			t.Fatalf("split at %d: got %x, consumed %d, err %v", split, got, consumed, err)
		}
	}
	other := bytes.Clone(inner)
	other[6] = 8
	next, err := EncodeTCPFrame(other)
	if err != nil {
		t.Fatal(err)
	}
	stream := append(bytes.Clone(frame), next...)
	for _, want := range [][]byte{inner, other} {
		got, consumed, err := DecodeTCPFrame(stream)
		if err != nil || consumed != TCPPrefixSize+len(want) || !bytes.Equal(got, want) {
			t.Fatalf("got %x, consumed %d, err %v; want %x", got, consumed, err, want)
		}
		stream = stream[consumed:]
	}
	if len(stream) != 0 {
		t.Fatalf("%d bytes left after two frames", len(stream))
	}
}

func TestTCPFrameLengthBounds(t *testing.T) {
	for _, n := range []int{minTCPMessage, MaxTCPMessageSize} {
		frame, err := EncodeTCPFrame(make([]byte, n))
		if err != nil {
			t.Fatal(err)
		}
		got, consumed, err := DecodeTCPFrame(frame)
		if err != nil || len(got) != n || consumed != n+TCPPrefixSize {
			t.Fatalf("length %d: got %d bytes, consumed %d, err %v", n, len(got), consumed, err)
		}
	}
	for _, n := range []uint32{0, minTCPMessage - 1, MaxTCPMessageSize + 1, ^uint32(0)} {
		prefix := binary.LittleEndian.AppendUint32(nil, n)
		got, consumed, err := DecodeTCPFrame(prefix)
		if !errors.Is(err, ErrTCPMessageLength) || got != nil || consumed != 0 {
			t.Fatalf("invalid prefix %d: got %x, consumed %d, err %v", n, got, consumed, err)
		}
	}
	for _, n := range []int{minTCPMessage - 1, MaxTCPMessageSize + 1} {
		if _, err := EncodeTCPFrame(make([]byte, n)); !errors.Is(err, ErrTCPMessageLength) {
			t.Fatalf("invalid encode length %d: got %v", n, err)
		}
	}
}
