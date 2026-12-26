package service_common

import (
	"context"
	"encoding/base64"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// PlayerOwnership 保存稳定的玩家归属，独立于服务注册的租约和发现目录。
type PlayerOwnership struct {
	client *clientv3.Client
	game   string
}

func OpenPlayerOwnership(endpoint, game string) (*PlayerOwnership, error) {
	client, err := newEtcdClient(endpoint, registrationTimeout)
	if err != nil {
		return nil, err
	}
	return &PlayerOwnership{client: client, game: game}, nil
}

// Claim 原子地创建归属或检查既有归属。不同 Game 并发登录时只有一个能成功。
func (o *PlayerOwnership) Claim(ctx context.Context, player string) (bool, error) {
	key := "player-owners/" + base64.RawURLEncoding.EncodeToString([]byte(player))
	result, err := o.client.Txn(ctx).
		If(clientv3.Compare(clientv3.Version(key), "=", 0)).
		Then(clientv3.OpPut(key, o.game)).
		Else(clientv3.OpGet(key)).
		Commit()
	if err != nil {
		return false, err
	}
	if result.Succeeded {
		return true, nil
	}
	owners := result.Responses[0].GetResponseRange().Kvs
	return len(owners) == 1 && string(owners[0].Value) == o.game, nil
}

func (o *PlayerOwnership) Close() error {
	return o.client.Close()
}
