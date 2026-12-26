package game

import (
	"context"
	"errors"
)

// Profile 只包含跨会话保存的字段，零值表示新玩家。
type Profile struct {
	Name     string
	Revision uint64
}

var ErrConflict = errors.New("玩家存档版本冲突")

// PlayerStore 使用认证身份作为主键。Save 仅在事务提交后返回成功。
// 同版本同内容的重放返回已提交的结果，其他过期版本返回 ErrConflict。
type PlayerStore interface {
	Load(ctx context.Context, player string) (Profile, error)
	Save(ctx context.Context, player string, expected uint64, name string) (Profile, error)
}

type Player struct {
	identity string
	// PlayerId 是玩法可选的数字角色编号，不作为存档主键。
	PlayerId int64
	Name     string
	Revision uint64
}

// Identity 返回认证后的稳定玩家标识。
func (p *Player) Identity() string {
	return p.identity
}
