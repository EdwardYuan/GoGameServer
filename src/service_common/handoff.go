package service_common

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

type GameWriter struct {
	Instance   string `json:"instance"`   // 实例名称
	Process    string `json:"process"`    // 进程名称
	Generation uint64 `json:"generation"` // 生成号
}

type Handoff struct {
	Partition string     `json:"partition"`      // 分区名称
	ID        string     `json:"operation_id"`   // 操作 ID
	Old       GameWriter `json:"old"`            // 旧的游戏写入器
	Target    GameWriter `json:"target"`         // 目标游戏写入器
	Phase     string     `json:"phase"`          // 阶段
	Deadline  time.Time  `json:"drain_deadline"` // 截止时间
}

const (
	HandoffPaused     = "paused"
	HandoffPublished  = "published"
	HandoffSuperseded = "superseded"
)

func HandoffKey(partition string) string { return "partition-handoffs/" + partition }
func HandoffOperationKey(partition, id string) string {
	return "partition-handoff-operations/" + partition + "/" + id
}
func HandoffReadyKey(partition string, writer GameWriter) string {
	return "partition-handoff-ready/" + partition + "/" + writer.Instance + "/" + writer.Process
}
func HandoffDrainedKey(partition, id string) string {
	return "partition-handoff-drained/" + partition + "/" + id
}

func OpenHandoffClient(endpoint string) (*clientv3.Client, error) {
	return newEtcdClient(endpoint, registrationTimeout)
}

func ReadHandoff(ctx context.Context, cli *clientv3.Client, key string) (Handoff, int64, error) {
	res, err := cli.Get(ctx, key)
	if err != nil || len(res.Kvs) == 0 {
		return Handoff{}, 0, err
	}
	var state Handoff
	kv := res.Kvs[0]
	if err := json.Unmarshal(kv.Value, &state); err != nil {
		return Handoff{}, 0, err
	}
	if state.ID == "" || state.Partition == "" || state.Old.Generation == 0 ||
		state.Target.Generation <= state.Old.Generation ||
		(state.Phase != HandoffPaused && state.Phase != HandoffPublished && state.Phase != HandoffSuperseded) {
		return Handoff{}, 0, errors.New("交接记录无效")
	}
	state.Deadline = state.Deadline.UTC()
	return state, kv.ModRevision, nil
}

// ReadyWriter checks a generation-specific, leased confirmation and returns
// comparisons that can bind publication to the exact service registration.
func ReadyWriter(ctx context.Context, cli *clientv3.Client, state Handoff) ([]clientv3.Cmp, error) {
	service, ready := ServiceKey(state.Target.Instance), HandoffReadyKey(state.Partition, state.Target)
	res, err := cli.Txn(ctx).Then(clientv3.OpGet(service), clientv3.OpGet(ready)).Commit()
	if err != nil {
		return nil, err
	}
	services, markers := res.Responses[0].GetResponseRange().Kvs, res.Responses[1].GetResponseRange().Kvs
	if len(services) != 1 || len(markers) != 1 || services[0].Lease == 0 || markers[0].Lease == 0 ||
		string(markers[0].Value) != state.ID {
		return nil, nil
	}
	info, err := UnmarshalServerInfo(string(services[0].Value))
	if err != nil {
		return nil, err
	}
	if info.Type != "game" || info.Partition != state.Partition || info.Writer != state.Target {
		return nil, nil
	}
	return []clientv3.Cmp{
		clientv3.Compare(clientv3.ModRevision(service), "=", services[0].ModRevision),
		clientv3.Compare(clientv3.ModRevision(ready), "=", markers[0].ModRevision),
	}, nil
}
