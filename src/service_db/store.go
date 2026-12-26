package service_db

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"GoGameServer/src/game"
	bolt "go.etcd.io/bbolt"
)

// Store 独占数据库文件，使用 bbolt 默认的同步提交。
type Store struct{ db *bolt.DB }

var profiles = []byte("profiles.v1")

func Open(path string) (*Store, error) {
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	if err = db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(profiles)
		return err
	}); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Load(ctx context.Context, id string) (game.Profile, error) {
	return s.access(ctx, id, 0, "", false)
}

func (s *Store) Save(ctx context.Context, id string, expected uint64, name string) (game.Profile, error) {
	return s.access(ctx, id, expected, name, true)
}

func (s *Store) access(ctx context.Context, id string, expected uint64, name string, write bool) (game.Profile, error) {
	var p game.Profile
	run := s.db.View
	if write {
		run = s.db.Update
	}
	err := run(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if id == "" || len(id) > 128 {
			return errors.New("存档主键非法")
		}
		b := tx.Bucket(profiles)
		key := []byte(id)
		if data := b.Get(key); data != nil {
			if err := json.Unmarshal(data, &p); err != nil {
				return err
			}
			if p.Revision == 0 || p.Name == "" {
				return errors.New("存档损坏")
			}
		}
		if !write {
			return nil
		}
		if name == "" || len(name) > 96 || expected == math.MaxUint64 {
			return errors.New("存档参数非法")
		}
		// 比较版本和写入在同一事务内，响应丢失后重发也不会再次递增。
		if p.Revision == expected+1 && p.Name == name {
			return nil
		}
		if p.Revision != expected {
			return game.ErrConflict
		}
		p = game.Profile{Name: name, Revision: expected + 1}
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		return b.Put(key, data)
	})
	if err != nil {
		return game.Profile{}, err
	}
	return p, nil
}
