package service_db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/game"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"

	"google.golang.org/protobuf/proto"
)

// DB 只接受 Proxy 转来的 Game 请求。单个工作协程按接收顺序执行事务。
type ServiceDB struct {
	*service_common.ServerCommon
	store                 profileStore
	link                  *service_common.ProxyLink
	registration          *service_common.Registration
	mu                    sync.Mutex
	queue                 chan dbJob
	done                  chan struct{}
	runCtx                context.Context
	cancelRun             context.CancelFunc
	stopOnce              sync.Once
	operations            map[string]storageOperation
	started               bool
	requireWriteAuthority bool
}

// dbJob 表示一个待执行的数据库事务作业。
type dbJob struct {
	msg     *pb.ProtoInternal
	send    func([]byte) error
	server  *service_common.ServerCommon
	started time.Time
}

// NewServiceDB 创建一个新的 ServiceDB 实例。
func NewServiceDB(name string, idx int) *ServiceDB {
	s := &ServiceDB{ServerCommon: service_common.NewServerCommon(name, idx), queue: make(chan dbJob, 128)}
	s.link = service_common.NewProxyLink(name, s.receive)
	return s
}

// Start 启动 ServiceDB 实例。
func (s *ServiceDB) Start() (err error) {
	s.mu.Lock()
	s.started = true
	s.mu.Unlock()
	defer func() {
		if err != nil {
			s.Stop()
		}
	}()
	if err = s.ServerCommon.Start(); err != nil {
		return err
	}
	if err = codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	switch os.Getenv("GGS_MYSQL_REQUIRE_WRITE_AUTHORITY") {
	case "", "0":
	case "1":
		if config.DBBackend != "" && config.DBBackend != "mysql" {
			return errors.New("强制写入授权需要 MySQL 后端")
		}
		for name, operation := range s.operations {
			if operation.guarded == nil {
				return fmt.Errorf("强制写入授权不支持未接入事务校验的领域操作 %q", name)
			}
		}
		s.requireWriteAuthority = true
	default:
		return errors.New("GGS_MYSQL_REQUIRE_WRITE_AUTHORITY 必须为 0 或 1")
	}
	store, err := openProfileStore(config.DBBackend, config.DBPath)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.store = store
	s.mu.Unlock()
	s.done = make(chan struct{})
	s.runCtx, s.cancelRun = context.WithCancel(context.Background())
	go s.Run()
	if err = s.link.Start(config.ProxyAddr); err != nil {
		return err
	}
	info := service_common.NewServerInfo(int32(s.Id), s.Name, "dbserver", "", 0)
	s.registration, err = service_common.RegisterService(config.EtcdUrl, info)
	return err
}

// openProfileStore 根据指定的后端和路径打开一个 profileStore。
func openProfileStore(backend, path string) (profileStore, error) {
	switch backend {
	case "", "mysql":
		ctx, cancel := context.WithTimeout(context.Background(), mysqlStartupLimit)
		defer cancel()
		store, err := openMySQLStore(ctx, os.Getenv(mysqlDSNEnv))
		if err != nil {
			return nil, err
		}
		return store, nil
	case "bbolt":
		if path == "" {
			return nil, errors.New("bbolt 必须指定 dbserver.path")
		}
		store, err := Open(path)
		if err != nil {
			return nil, err
		}
		return store, nil
	default:
		return nil, errors.New("dbserver.backend 必须为 mysql 或 bbolt")
	}
}

// Stop 停止 ServiceDB 实例。
func (s *ServiceDB) Stop() {
	s.stopOnce.Do(func() {
		s.ServerCommon.Stop()
		s.mu.Lock()
		close(s.queue)
		s.mu.Unlock()
		s.registration.Stop()
		if s.done != nil {
			select {
			case <-s.done:
			case <-time.After(3 * time.Second):
				lib.SugarLogger.Errorf("DB 停机排空超时 instance=%s queued=%d", s.Name, len(s.queue))
				s.cancelRun()
				<-s.done
			}
			s.cancelRun()
		}
		s.link.FlushAndStop()
		if s.store != nil {
			lib.LogIfError(s.store.Close(), "关闭存档后端失败")
		}
	})
}

// Ready 返回 ServiceDB 实例是否准备好接收请求。
func (s *ServiceDB) Ready() bool {
	return !s.Draining() && s.registration.Current() && s.link.Ready()
}

// QueueDepth 返回当前队列中待处理的作业数量。
func (s *ServiceDB) QueueDepth() int { return len(s.queue) }

// WriteRequestMetrics 将请求指标写入指定的 io.Writer。
func (s *ServiceDB) WriteRequestMetrics(w io.Writer) {
	s.ServerCommon.WriteRequestMetrics(w)
	s.mu.Lock()
	store, ok := s.store.(*mysqlStore)
	s.mu.Unlock()
	if ok {
		stats := store.db.Stats()
		fmt.Fprintf(w, "# TYPE ggs_db_pool_wait_total counter\nggs_db_pool_wait_total %d\n", stats.WaitCount)
		fmt.Fprintf(w, "# TYPE ggs_db_pool_wait_seconds_total counter\nggs_db_pool_wait_seconds_total %g\n", stats.WaitDuration.Seconds())
		fmt.Fprintf(w, "# TYPE ggs_db_pool_in_use gauge\nggs_db_pool_in_use %d\n", stats.InUse)
	}
}

// receive 处理接收到的请求消息。
func (s *ServiceDB) receive(msg *pb.ProtoInternal, send func([]byte) error) {
	if msg.Cmd != pb.InternalProfileRequest || msg.Dst != s.Name || msg.RequestId == 0 {
		return
	}
	j := dbJob{msg: msg, send: send, server: s.ServerCommon, started: time.Now()}
	if msg.AdmissionExpired() {
		s.Observe(msg, "db_admission", "deadline", j.started)
		j.reply(pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED, nil)
		return
	}
	s.mu.Lock()
	if s.Draining() {
		s.mu.Unlock()
		j.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil)
		return
	}
	select {
	case s.queue <- j:
		s.mu.Unlock()
	default:
		s.mu.Unlock()
		s.Observe(msg, "db_admission", "overloaded", j.started)
		j.reply(pb.RouteStatus_ROUTE_OVERLOADED, nil)
	}
}

// Run 启动 ServiceDB 实例的主循环。
func (s *ServiceDB) Run() {
	defer close(s.done)
	for j := range s.queue {
		if j.msg.AdmissionExpired() {
			s.Observe(j.msg, "db_queue_wait", "deadline", j.started)
			j.reply(pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED, nil)
			continue
		}
		if s.runCtx.Err() != nil {
			j.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil)
			continue
		}
		s.Observe(j.msg, "db_queue_wait", "accepted", j.started)
		var req pb.ProfileRequest
		if proto.Unmarshal(j.msg.Data, &req) != nil {
			j.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil)
			continue
		}
		ctx, cancel := context.WithDeadline(s.runCtx, time.UnixMilli(j.msg.DeadlineUnixMilli))
		if ctx.Err() != nil {
			cancel()
			j.reply(pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED, nil)
			continue
		}
		if req.AuthorityCheck != nil {
			s.runAuthorityCheck(ctx, j, &req)
			cancel()
			continue
		}
		if req.Operation != "" {
			s.runStorageOperation(ctx, j, &req)
			cancel()
			continue
		}
		txStarted := time.Now()
		operation := "db_load"
		var p game.Profile
		var err error
		if req.Save {
			operation = "db_save"
			p, err = s.saveProfile(ctx, j.msg, &req)
		} else {
			p, err = s.store.Load(ctx, req.PlayerId)
		}
		cancel()
		conflict := errors.Is(err, game.ErrConflict)
		outcome := "ok"
		switch {
		case errors.Is(err, ErrWriteAuthorityLost):
			outcome = "write_authority_lost"
		case conflict:
			outcome = "conflict"
		case errors.Is(err, context.DeadlineExceeded):
			outcome = "deadline"
		case err != nil:
			outcome = "error"
		}
		s.Observe(j.msg, operation, outcome, txStarted)
		if errors.Is(err, ErrWriteAuthorityLost) {
			j.reply(pb.RouteStatus_ROUTE_WRITE_AUTHORITY_LOST, nil)
			continue
		}
		if err != nil && !conflict {
			status := pb.RouteStatus_ROUTE_UNAVAILABLE
			if req.Save {
				status = pb.RouteStatus_ROUTE_RESULT_UNKNOWN
			} else if errors.Is(err, context.DeadlineExceeded) {
				status = pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED
			}
			if _, mysqlBackend := s.store.(*mysqlStore); mysqlBackend {
				err = mysqlOperationError("MySQL "+operation, err)
			}
			lib.SugarLogger.Errorf("存档失败 player=%q request=%d save=%t: %v", req.PlayerId, j.msg.RequestId, req.Save, err)
			j.reply(status, nil)
			continue
		}
		j.replyMessage(&pb.ProfileResponse{PlayerId: req.PlayerId, Name: p.Name, Revision: p.Revision, Conflict: conflict})
	}
}

// saveProfile 保存玩家的档案信息。
func (s *ServiceDB) saveProfile(ctx context.Context, msg *pb.ProtoInternal, req *pb.ProfileRequest) (game.Profile, error) {
	if !s.requireWriteAuthority && req.WriteAuthority == nil {
		return s.store.Save(ctx, req.PlayerId, req.ExpectedRevision, req.Name)
	}
	store, ok := s.store.(*mysqlStore)
	if !ok {
		return game.Profile{}, ErrWriteAuthorityLost
	}
	authority := requestWriteAuthority(msg, req)
	authority.metrics = s.ServerCommon
	return store.saveProfile(ctx, req.PlayerId, req.ExpectedRevision, req.Name, &authority)
}

// reply 发送回复消息。
func (j dbJob) reply(status pb.RouteStatus, data []byte) {
	packet, err := codec.EncodeMessage(&pb.ProtoInternal{Cmd: pb.InternalProfileResponse, Dst: j.msg.Src, RequestId: j.msg.RequestId, Status: status, Data: data,
		OriginGate: j.msg.OriginGate, OriginRequestId: j.msg.OriginRequestId})
	if err == nil {
		err = j.send(packet)
	}
	outcome := service_common.RouteOutcome(status)
	if err != nil {
		outcome = "send_error"
	}
	j.server.Observe(j.msg, "db_reply", outcome, j.started)
	lib.LogIfError(err, "DB 发送存档结果失败")
}
