package service_db

import (
	"context"

	"GoGameServer/src/game"
)

// profileStore 定义玩家存档后端的契约。首次读取返回零值；
// 保存原子地比较并递增版本。重发同预期版本、同昵称的请求时，
// 如果存档仍是该次提交的结果，则直接返回该结果；其他版本不匹配返回 game.ErrConflict。
type profileStore interface {
	Load(ctx context.Context, id string) (game.Profile, error)
	Save(ctx context.Context, id string, expected uint64, name string) (game.Profile, error)
	Close() error
}
