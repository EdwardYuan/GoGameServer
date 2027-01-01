package service_common

import (
	"context"
	"encoding/base64"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// PlayerOwnership 保存稳定的玩家归属，独立于服务注册的租约和发现目录。
type PlayerOwnership struct {
	client     *clientv3.Client // etcd 客户端
	partition  string           // 当前分区
	partitions []string         // 分区列表
}

func OpenPlayerOwnership(endpoint, partition string, partitions []string) (*PlayerOwnership, error) {
	if len(partitions) == 0 {
		partitions = []string{partition}
	}
	partitions = slices.Clone(partitions)
	slices.Sort(partitions)
	for i, name := range partitions {
		if name == "" || strings.ContainsAny(name, "/ \t\r\n") || (i > 0 && name == partitions[i-1]) {
			return nil, fmt.Errorf("无效或重复的 Game 分区 %q", name)
		}
	}
	if !slices.Contains(partitions, partition) {
		return nil, fmt.Errorf("本地 Game 分区 %q 不在分配列表中", partition)
	}
	client, err := newEtcdClient(endpoint, registrationTimeout)
	if err != nil {
		return nil, err
	}
	return &PlayerOwnership{client: client, partition: partition, partitions: partitions}, nil
}

// Resolve 原子地读取或分配归属，现有记录（包括旧 game_N 记录）优先。
// 交接目标只校验现有归属，不得重新分配。
func (o *PlayerOwnership) Resolve(ctx context.Context, player string, allocate bool) (string, error) {
	key := "player-owners/" + base64.RawURLEncoding.EncodeToString([]byte(player))
	txn := o.client.Txn(ctx)
	var candidate string
	if allocate {
		hash := fnv.New64a()
		_, _ = hash.Write([]byte(player))
		candidate = o.partitions[hash.Sum64()%uint64(len(o.partitions))]
		txn = txn.If(clientv3.Compare(clientv3.Version(key), "=", 0)).
			Then(clientv3.OpPut(key, candidate)).Else(clientv3.OpGet(key))
	} else {
		txn = txn.Then(clientv3.OpGet(key))
	}
	result, err := txn.Commit()
	if err != nil {
		return "", err
	}
	if allocate && result.Succeeded {
		return candidate, nil
	}
	owners := result.Responses[0].GetResponseRange().Kvs
	if len(owners) != 1 || len(owners[0].Value) == 0 {
		return "", fmt.Errorf("玩家归属记录不存在或无效")
	}
	return string(owners[0].Value), nil
}

func (o *PlayerOwnership) Close() error {
	return o.client.Close()
}
