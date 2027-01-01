package service_db

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"GoGameServer/src/service_common"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// HandoffController 管理分区的交接操作，包括启动、恢复和写入指标
type HandoffController struct {
	db      *sql.DB
	etcd    *clientv3.Client
	metrics service_common.ServerCommon
}

// WriteMetrics 将指标写入指定的 io.Writer
func (c *HandoffController) WriteMetrics(w io.Writer) {
	c.metrics.WriteRequestMetrics(w)
}

// Recover 从指定的分区和 ID 恢复数据
func (c *HandoffController) Recover(ctx context.Context, partition, id string) (err error) {
	started := time.Now()
	defer func() {
		observeStage(&c.metrics, "handoff_recovery", started, err)
	}()
	return c.Resume(ctx, partition, id)
}

// OpenHandoffController 打开一个 HandoffController 实例
func OpenHandoffController(ctx context.Context, endpoint string) (*HandoffController, error) {
	if os.Getenv("GGS_MYSQL_HANDOFF_DSN") == "" {
		return nil, errors.New("必须设置 GGS_MYSQL_HANDOFF_DSN")
	}
	db, err := openMySQLPool(os.Getenv("GGS_MYSQL_HANDOFF_DSN"), false)
	if err != nil {
		return nil, err
	}
	if err := checkMySQLSchema(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	cli, err := service_common.OpenHandoffClient(endpoint)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &HandoffController{db: db, etcd: cli}, nil
}

func (c *HandoffController) Close() {
	c.etcd.Close()
	c.db.Close()
}

// validHandoffKey 验证给定的键是否符合 Handoff 键的要求
func validHandoffKey(key string) bool {
	return key != "" && len(key) <= 128 && strings.IndexFunc(key, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.')
	}) < 0
}

// authority 从数据库中获取指定分区的写入权限和操作 ID
func (c *HandoffController) authority(ctx context.Context, partition string) (service_common.GameWriter, string, error) {
	var writer service_common.GameWriter
	var operation string
	err := c.db.QueryRowContext(ctx, `SELECT game_instance, LOWER(HEX(process_id)), generation, operation_id
		FROM partition_write_authority WHERE partition_id = ?`, []byte(partition)).
		Scan(&writer.Instance, &writer.Process, &writer.Generation, &operation)
	return writer, operation, err
}

// HandoffStatus 表示 Handoff 操作的状态
type HandoffStatus struct {
	Operation      service_common.Handoff    `json:"operation"`
	MySQLWriter    service_common.GameWriter `json:"mysql_writer"`
	MySQLOperation string                    `json:"mysql_operation_id"`
}

// Status 返回指定分区和 ID 的 Handoff 状态
func (c *HandoffController) Status(ctx context.Context, partition, id string) (HandoffStatus, error) {
	if !validHandoffKey(partition) || id != "" && !validHandoffKey(id) {
		return HandoffStatus{}, errors.New("无效的分区或操作 ID")
	}
	key := service_common.HandoffKey(partition)
	if id != "" {
		key = service_common.HandoffOperationKey(partition, id)
	}
	state, rev, err := service_common.ReadHandoff(ctx, c.etcd, key)
	if err != nil {
		return HandoffStatus{}, err
	}
	if rev == 0 || state.Partition != partition || id != "" && state.ID != id {
		return HandoffStatus{}, errors.New("找不到交接操作")
	}
	writer, operation, err := c.authority(ctx, partition)
	return HandoffStatus{state, writer, operation}, err
}

// Start 启动一个新的 Handoff 操作
func (c *HandoffController) Start(ctx context.Context, partition, id string, expected uint64, target service_common.GameWriter, drain time.Duration) error {
	process, err := hex.DecodeString(target.Process)
	if !validHandoffKey(partition) || !validHandoffKey(id) || !validHandoffKey(target.Instance) ||
		!strings.HasPrefix(target.Instance, "game_") || err != nil || len(process) != 16 ||
		expected == 0 || expected == math.MaxUint64 || drain <= 0 || drain > time.Minute {
		return errors.New("无效的交接参数")
	}
	target.Process, target.Generation = hex.EncodeToString(process), expected+1
	key, opKey := service_common.HandoffKey(partition), service_common.HandoffOperationKey(partition, id)
	existing, opRev, err := service_common.ReadHandoff(ctx, c.etcd, opKey)
	if err != nil {
		return err
	}
	if opRev != 0 {
		return c.resumeMatching(ctx, existing, partition, id, expected, target)
	}
	current, rev, err := service_common.ReadHandoff(ctx, c.etcd, key)
	if err != nil {
		return err
	}
	if rev != 0 && current.ID == id {
		return c.resumeMatching(ctx, current, partition, id, expected, target)
	}
	writer, operation, err := c.authority(ctx, partition)
	if err != nil {
		return err
	}
	if writer.Generation != expected || (writer.Instance == target.Instance && writer.Process == target.Process) {
		return errors.New("预期旧代次过期或目标就是当前写入进程")
	}
	checks := []clientv3.Cmp{clientv3.Compare(clientv3.ModRevision(key), "=", rev), clientv3.Compare(clientv3.Version(opKey), "=", 0)}
	var puts []clientv3.Op
	if rev != 0 {
		if current.Partition != partition || current.Target != writer || current.ID != operation {
			return errors.New("分区交接未推进代次或控制面状态不一致")
		}
		switch current.Phase {
		case service_common.HandoffPublished:
		case service_common.HandoffPaused:
			// 已撤权但目标无法就绪时，可发起更高代次交接。
			current.Phase = service_common.HandoffSuperseded
			data, _ := json.Marshal(current)
			puts = append(puts, clientv3.OpPut(service_common.HandoffOperationKey(partition, current.ID), string(data)))
		default:
			return errors.New("分区交接状态不一致")
		}
	}
	serviceKey := service_common.ServiceKey(target.Instance)
	service, err := c.etcd.Get(ctx, serviceKey)
	if err != nil {
		return err
	}
	if len(service.Kvs) != 1 || service.Kvs[0].Lease == 0 {
		return errors.New("目标 Game 尚未注册")
	}
	info, err := service_common.UnmarshalServerInfo(string(service.Kvs[0].Value))
	if err != nil || info.Type != "game" || !info.Standby || info.Partition != partition || info.Writer != target {
		return errors.New("目标 Game 注册信息与待命进程不匹配")
	}
	checks = append(checks, clientv3.Compare(clientv3.ModRevision(serviceKey), "=", service.Kvs[0].ModRevision))
	state := service_common.Handoff{Partition: partition, ID: id, Old: writer, Target: target,
		Phase: service_common.HandoffPaused, Deadline: time.Now().UTC().Add(drain)}
	data, _ := json.Marshal(state)
	puts = append(puts, clientv3.OpPut(key, string(data)), clientv3.OpPut(opKey, string(data)))
	result, err := c.etcd.Txn(ctx).If(checks...).Then(puts...).Commit()
	if err != nil {
		return err
	}
	if !result.Succeeded {
		existing, opRev, err := service_common.ReadHandoff(ctx, c.etcd, opKey)
		if err != nil {
			return err
		}
		if opRev != 0 {
			return c.resumeMatching(ctx, existing, partition, id, expected, target)
		}
		return errors.New("交接状态已变化，请查询后重试")
	}
	return c.Resume(ctx, partition, id)
}

// resumeMatching 恢复匹配的 Handoff 操作
func (c *HandoffController) resumeMatching(ctx context.Context, existing service_common.Handoff, partition, id string, expected uint64, target service_common.GameWriter) error {
	if existing.Partition != partition || existing.ID != id || existing.Old.Generation != expected || existing.Target != target {
		return errors.New("操作 ID 已用于不同的交接请求")
	}
	return c.Resume(ctx, partition, id)
}

// Resume 恢复指定分区和 ID 的 Handoff 操作
func (c *HandoffController) Resume(ctx context.Context, partition, id string) (err error) {
	if !validHandoffKey(partition) || !validHandoffKey(id) {
		return errors.New("无效的分区或操作 ID")
	}
	key, opKey := service_common.HandoffKey(partition), service_common.HandoffOperationKey(partition, id)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	var drainStarted, readyStarted time.Time
	defer func() {
		if !drainStarted.IsZero() {
			observeStage(&c.metrics, "handoff_drain", drainStarted, err)
		}
		if !readyStarted.IsZero() {
			observeStage(&c.metrics, "handoff_target_ready", readyStarted, err)
		}
	}()
	for {
		op, opRev, err := service_common.ReadHandoff(ctx, c.etcd, opKey)
		if err != nil {
			return err
		}
		if opRev == 0 || op.Partition != partition || op.ID != id || op.Phase == service_common.HandoffSuperseded {
			return errors.New("操作不存在或已被后续交接替代")
		}
		if op.Phase == service_common.HandoffPublished {
			return nil
		}
		state, rev, err := service_common.ReadHandoff(ctx, c.etcd, key)
		if err != nil {
			return err
		}
		if state != op {
			// 两次读取之间，其他执行者可能刚完成同一操作。
			if state.ID == id && state.Phase == service_common.HandoffPublished {
				continue
			}
			return errors.New("当前分区操作已变化")
		}
		writer, operation, err := c.authority(ctx, partition)
		if err != nil {
			return err
		}
		switch {
		case writer == state.Old:
			if drainStarted.IsZero() {
				drainStarted = time.Now()
			}
			ack, err := c.etcd.Get(ctx, service_common.HandoffDrainedKey(partition, id))
			if err != nil {
				return err
			}
			drained := len(ack.Kvs) == 1 && string(ack.Kvs[0].Value) == state.Old.Process
			if drained || !time.Now().Before(state.Deadline) {
				outcome := "timeout"
				if drained {
					outcome = "acknowledged"
				}
				c.metrics.Observe(nil, "handoff_drain", outcome, drainStarted)
				drainStarted = time.Time{}
				if err := c.advance(ctx, state); err != nil {
					return err
				}
				continue
			}
		case writer == state.Target && operation == id:
			if readyStarted.IsZero() {
				readyStarted = time.Now()
			}
			checks, err := service_common.ReadyWriter(ctx, c.etcd, state)
			if err != nil {
				return err
			}
			if len(checks) != 0 {
				checks = append(checks, clientv3.Compare(clientv3.ModRevision(key), "=", rev),
					clientv3.Compare(clientv3.ModRevision(opKey), "=", opRev))
				state.Phase = service_common.HandoffPublished
				data, _ := json.Marshal(state)
				result, err := c.etcd.Txn(ctx).If(checks...).Then(clientv3.OpPut(key, string(data)),
					clientv3.OpPut(opKey, string(data)), clientv3.OpDelete(service_common.HandoffDrainedKey(partition, id))).Commit()
				if err != nil {
					return err
				}
				if result.Succeeded {
					return nil
				}
			}
		default:
			return errors.New("MySQL 授权与交接状态不一致，登录保持暂停")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// advance 推进 MySQL 写入代次
func (c *HandoffController) advance(ctx context.Context, state service_common.Handoff) error {
	// UPDATE takes the exclusive lock on the same row used by protected writes.
	// A lost response is resolved on Resume by reading the writer and operation ID.
	started := time.Now()
	_, err := c.db.ExecContext(ctx, `UPDATE partition_write_authority
		SET generation = ?, game_instance = ?, process_id = UNHEX(?), operation_id = ?
		WHERE partition_id = ? AND generation = ? AND game_instance = ? AND process_id = UNHEX(?)`,
		state.Target.Generation, []byte(state.Target.Instance), state.Target.Process, []byte(state.ID),
		[]byte(state.Partition), state.Old.Generation, []byte(state.Old.Instance), state.Old.Process)
	observeStage(&c.metrics, "handoff_generation_update", started, err)
	if err != nil {
		return fmt.Errorf("推进 MySQL 写入代次: %w", err)
	}
	return nil
}
