package service_db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"GoGameServer/src/game"
)

func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	open := func() *Store {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ctx := t.Context()
	s := open()
	want := game.Profile{Name: "小红", Revision: 1}
	if p, err := s.Save(ctx, "alice", 0, want.Name); err != nil || p != want {
		t.Fatal(p, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(ctx, "alice", 1, "失败"); err == nil {
		t.Fatal("关闭后误报成功")
	}
	s = open()
	defer s.Close()
	if p, err := s.Load(ctx, "alice"); err != nil || p != want {
		t.Fatal(p, err)
	}
	if p, err := s.Load(ctx, "bob"); err != nil || p != (game.Profile{}) {
		t.Fatal(p, err)
	}
	if p, err := s.Save(ctx, "alice", 0, want.Name); err != nil || p != want {
		t.Fatal(p, err)
	}
	if _, err := s.Save(ctx, "alice", 0, "冲突"); !errors.Is(err, game.ErrConflict) {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Save(cancelled, "alice", 1, "取消"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if p, err := s.Load(ctx, "alice"); err != nil || p != want {
		t.Fatal(p, err)
	}
	if p, err := s.Save(ctx, "alice", 1, "新名"); err != nil || p.Revision != 2 {
		t.Fatal(p, err)
	}
	if _, err := s.Save(ctx, "alice", 0, want.Name); !errors.Is(err, game.ErrConflict) {
		t.Fatal("后续修改完成后仍接受过期请求", err)
	}
	if p, err := s.Load(ctx, "alice"); err != nil || p.Revision != 2 || p.Name != "新名" {
		t.Fatal(p, err)
	}
}
