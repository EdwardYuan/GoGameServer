package service_db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"GoGameServer/src/game"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
	"google.golang.org/protobuf/proto"
)

// StorageHandler runs on the DB worker. The handler must respect ctx and
// enforce any resource-level authorization required by the operation.
type StorageHandler func(ctx context.Context, profiles game.PlayerStore, payload []byte) ([]byte, error)

// GuardedStorageHandler owns its business transaction and idempotency. It
// must call authority.LockPlayer or LockResource before each mutation and
// roll back on authorization failure. Return game.ErrConflict only for a
// definite business rejection and propagate ErrWriteAuthorityLost on denial.
type GuardedStorageHandler func(ctx context.Context, authority WriteAuthority, payload []byte) ([]byte, error)

type storageOperation struct {
	sources map[string]struct{}
	handle  StorageHandler
	guarded GuardedStorageHandler
}

// RegisterStorageOperation binds an operation to explicitly allowed Game
// instances before Start. Source names come from the Proxy connection binding.
func (s *ServiceDB) RegisterStorageOperation(name string, sources []string, handle StorageHandler) error {
	return s.registerStorageOperation(name, sources, handle, nil)
}

// RegisterGuardedStorageOperation is the transactional authorization variant
// of RegisterStorageOperation.
func (s *ServiceDB) RegisterGuardedStorageOperation(name string, sources []string, handle GuardedStorageHandler) error {
	return s.registerStorageOperation(name, sources, nil, handle)
}

func (s *ServiceDB) registerStorageOperation(name string, sources []string, handle StorageHandler, guarded GuardedStorageHandler) error {
	if strings.TrimSpace(name) == "" || len(sources) == 0 || (handle == nil && guarded == nil) {
		return errors.New("领域操作需要名称、允许的来源和处理器")
	}
	allowed := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		if suffix, ok := strings.CutPrefix(source, "game_"); !ok || suffix == "" {
			return fmt.Errorf("领域操作来源不是 Game 实例：%q", source)
		}
		allowed[source] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.Draining() {
		return errors.New("领域操作必须在 DB 启动前注册")
	}
	if _, exists := s.operations[name]; exists {
		return fmt.Errorf("领域操作已注册：%q", name)
	}
	if s.operations == nil {
		s.operations = make(map[string]storageOperation)
	}
	s.operations[name] = storageOperation{sources: allowed, handle: handle, guarded: guarded}
	return nil
}

func (s *ServiceDB) runStorageOperation(ctx context.Context, j dbJob, req *pb.ProfileRequest) {
	op := s.operations[req.Operation]
	if _, allowed := op.sources[j.msg.Src]; !allowed ||
		req.PlayerId != "" || req.Save || req.ExpectedRevision != 0 || req.Name != "" {
		j.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil)
		return
	}
	started := time.Now()
	var payload []byte
	var err error
	switch {
	case op.guarded != nil:
		if _, mysql := s.store.(*mysqlStore); !mysql {
			j.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil)
			return
		}
		authority := requestWriteAuthority(j.msg, req)
		authority.metrics = s.ServerCommon
		payload, err = op.guarded(ctx, authority, req.Payload)
	case s.requireWriteAuthority || req.WriteAuthority != nil:
		j.reply(pb.RouteStatus_ROUTE_WRITE_AUTHORITY_LOST, nil)
		return
	default:
		payload, err = op.handle(ctx, s.store, req.Payload)
	}
	if err != nil {
		status := pb.RouteStatus_ROUTE_RESULT_UNKNOWN
		switch {
		case errors.Is(err, ErrWriteAuthorityLost):
			status = pb.RouteStatus_ROUTE_WRITE_AUTHORITY_LOST
		case errors.Is(err, game.ErrConflict):
			status = pb.RouteStatus_ROUTE_STORAGE_CONFLICT
		}
		s.Observe(j.msg, "db_storage_execute", service_common.RouteOutcome(status), started)
		j.reply(status, nil)
		return
	}
	s.Observe(j.msg, "db_storage_execute", "ok", started)
	j.replyMessage(&pb.ProfileResponse{Operation: req.Operation, Payload: payload})
}

func (j dbJob) replyMessage(res *pb.ProfileResponse) {
	data, err := proto.Marshal(res)
	if err != nil {
		j.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil)
		return
	}
	j.reply(pb.RouteStatus_ROUTE_OK, data)
}
