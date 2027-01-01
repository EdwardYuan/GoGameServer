package service_db

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"GoGameServer/src/game"
)

// mysqlStore 拥有由启动阶段创建并交给它的连接池。
type mysqlStore struct {
	db *sql.DB
}

var _ profileStore = (*mysqlStore)(nil)

func (s *mysqlStore) Close() error { return s.db.Close() }

func (s *mysqlStore) Load(ctx context.Context, id string) (game.Profile, error) {
	if err := ctx.Err(); err != nil {
		return game.Profile{}, err
	}
	if id == "" || len(id) > 128 {
		return game.Profile{}, errors.New("存档主键非法")
	}
	var p game.Profile
	err := s.db.QueryRowContext(ctx,
		"SELECT name, revision FROM player_profiles WHERE player_id = ?", []byte(id),
	).Scan(&p.Name, &p.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return game.Profile{}, nil
	}
	if err != nil {
		return game.Profile{}, err
	}
	return p, nil
}

func (s *mysqlStore) Save(ctx context.Context, id string, expected uint64, name string) (game.Profile, error) {
	return s.saveProfile(ctx, id, expected, name, nil)
}

func (s *mysqlStore) saveProfile(ctx context.Context, id string, expected uint64, name string, authority *WriteAuthority) (game.Profile, error) {
	if err := ctx.Err(); err != nil {
		return game.Profile{}, err
	}
	if id == "" || len(id) > 128 {
		return game.Profile{}, errors.New("存档主键非法")
	}
	if name == "" || len(name) > 96 || expected == math.MaxUint64 {
		return game.Profile{}, errors.New("存档参数非法")
	}
	for {
		p, err := s.save(ctx, []byte(id), expected, name, authority)
		if !errors.Is(err, errConcurrentProfileInsert) {
			return p, err
		}
	}
}

var errConcurrentProfileInsert = errors.New("玩家存档已被并发创建")

func (s *mysqlStore) save(ctx context.Context, id []byte, expected uint64, name string, authority *WriteAuthority) (game.Profile, error) {
	// READ COMMITTED 避免查询不存在的主键时锁住间隙；首次创建由主键约束仲裁。
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return game.Profile{}, err
	}
	defer tx.Rollback()

	if authority != nil {
		if err := authority.LockPlayer(ctx, tx, string(id)); err != nil {
			return game.Profile{}, err
		}
	}
	p, err := updateProfile(ctx, tx, id, expected, name)
	if err != nil {
		return game.Profile{}, err
	}
	if err := tx.Commit(); err != nil {
		return game.Profile{}, err
	}
	return p, nil
}

func updateProfile(ctx context.Context, tx *sql.Tx, id []byte, expected uint64, name string) (game.Profile, error) {
	var current game.Profile
	err := tx.QueryRowContext(ctx,
		"SELECT name, revision FROM player_profiles WHERE player_id = ? FOR UPDATE", id,
	).Scan(&current.Name, &current.Revision)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return game.Profile{}, err
	}

	next := game.Profile{Name: name, Revision: expected + 1}
	if current == next {
		return current, nil
	}
	if current.Revision != expected {
		return game.Profile{}, game.ErrConflict
	}

	if missing {
		_, err = tx.ExecContext(ctx,
			"INSERT INTO player_profiles (player_id, name, revision) VALUES (?, ?, ?)", id, next.Name, next.Revision)
		if mysqlErrorNumber(err) == 1062 {
			// 先回滚并释放锁，再重新读取已提交的存档，判定是重发还是冲突。
			return game.Profile{}, errConcurrentProfileInsert
		}
	} else {
		_, err = tx.ExecContext(ctx,
			"UPDATE player_profiles SET name = ?, revision = ? WHERE player_id = ?", next.Name, next.Revision, id)
	}
	if err != nil {
		return game.Profile{}, err
	}
	return next, nil
}
