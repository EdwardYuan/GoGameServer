package service_game

import (
	"context"
	"errors"
	"math"
	"os"
	"strconv"
	"strings"

	"GoGameServer/src/config"
	"GoGameServer/src/game"
	"GoGameServer/src/pb"

	"google.golang.org/protobuf/proto"
)

type storageClient struct {
	rpc        *serviceRPC // RPC 客户端
	target     string      // 目标地址
	partition  string      // 分区
	generation uint64      // 代次
}

func (gs *GameServer) configureStorage() error {
	switch config.StorageMode {
	case "", "off":
		if config.StorageMode == "" && config.StorageTarget != "" {
			return errors.New("配置存档目标时必须指定 storage.mode")
		}
		return nil
	case "db":
		if suffix, ok := strings.CutPrefix(config.StorageTarget, "dbserver_"); !ok || suffix == "" || gs.sessions == nil {
			return errors.New("存档需要玩家会话和明确的 storage.target，例如 dbserver_1")
		}
		client := &storageClient{rpc: &gs.rpc, target: config.StorageTarget, partition: gs.partition}
		if value := os.Getenv("GGS_GAME_WRITE_GENERATION"); value != "" {
			generation, err := strconv.ParseUint(value, 10, 64)
			if err != nil || generation == 0 || gs.partition == "" || len(gs.partition) > 128 {
				return errors.New("GGS_GAME_WRITE_GENERATION 需要正整数代次和有效的 Game 分区")
			}
			client.generation = generation
		}
		gs.store = client
		return nil
	default:
		return errors.New("storage.mode 必须为 off 或 db")
	}
}

func (c *storageClient) Load(ctx context.Context, id string) (game.Profile, error) {
	return c.request(ctx, &pb.ProfileRequest{PlayerId: id})
}

func (c *storageClient) Save(ctx context.Context, id string, expected uint64, name string) (game.Profile, error) {
	return c.request(ctx, &pb.ProfileRequest{PlayerId: id, Save: true, ExpectedRevision: expected, Name: name})
}

// CheckPlayerWriteAuthority reports whether this process currently holds the
// specified generation for a player in its local partition. Call after Start
// with a deadline, outside the Game loop. It cannot authorize a later write.
func (gs *GameServer) CheckPlayerWriteAuthority(ctx context.Context, player string, generation uint64) (bool, error) {
	client, ok := gs.store.(*storageClient)
	if !ok || gs.partition == "" || generation == 0 || player == "" || len(player) > 128 {
		return false, errors.New("写入授权检查参数无效或未配置 DB 分区")
	}
	reply, err := client.exchange(ctx, &pb.ProfileRequest{
		PlayerId:       player,
		AuthorityCheck: &pb.WriteAuthorityCheck{Partition: gs.partition, Generation: generation},
	})
	if err != nil {
		return false, err
	}
	if reply.PlayerId != player {
		return false, invalidStorageResponse(false)
	}
	return reply.WriteAuthorized, nil
}

func (c *storageClient) request(ctx context.Context, req *pb.ProfileRequest) (game.Profile, error) {
	var zero game.Profile
	res, err := c.exchange(ctx, req)
	if err != nil {
		return zero, err
	}
	if res.PlayerId != req.PlayerId {
		return zero, invalidStorageResponse(req.Save)
	}
	if res.Conflict {
		return zero, game.ErrConflict
	}
	if (res.Revision == 0) != (res.Name == "") || len(res.Name) > 96 ||
		req.Save && (req.ExpectedRevision == math.MaxUint64 || res.Revision != req.ExpectedRevision+1 || res.Name != req.Name) {
		return zero, invalidStorageResponse(req.Save)
	}
	return game.Profile{Name: res.Name, Revision: res.Revision}, nil
}

// CallStorageOperation is the transport adapter for game-specific typed
// clients. Call it after Start with a deadline, outside the Game event loop.
func (gs *GameServer) CallStorageOperation(ctx context.Context, operation string, req, res proto.Message) error {
	if operation == "" {
		return errors.New("领域操作名称不能为空")
	}
	client, ok := gs.store.(*storageClient)
	if !ok {
		return errors.New("未启用 DB 存储")
	}
	payload, err := proto.Marshal(req)
	if err != nil {
		return err
	}
	reply, err := client.exchange(ctx, &pb.ProfileRequest{Operation: operation, Payload: payload})
	if err != nil {
		return err
	}
	if err := proto.Unmarshal(reply.Payload, res); err != nil {
		return errors.Join(ErrStorageResultUnknown, err)
	}
	return nil
}

func (c *storageClient) exchange(ctx context.Context, req *pb.ProfileRequest) (*pb.ProfileResponse, error) {
	if c.rpc.directory.Candidate("dbserver", c.target) == "" {
		return nil, errors.New("存档服务未就绪")
	}
	mayWrite := req.Save || req.Operation != ""
	if mayWrite && c.generation != 0 {
		req.WriteAuthority = &pb.WriteAuthorityCheck{Partition: c.partition, Generation: c.generation}
	}
	data, err := proto.Marshal(req)
	if err != nil {
		return nil, err
	}
	data, err = c.rpc.call(ctx, c.target, pb.InternalProfileRequest, pb.InternalProfileResponse, data, mayWrite)
	if err != nil {
		return nil, err
	}
	var res pb.ProfileResponse
	if proto.Unmarshal(data, &res) != nil || res.Operation != req.Operation {
		return nil, invalidStorageResponse(mayWrite)
	}
	return &res, nil
}

func invalidStorageResponse(mayWrite bool) error {
	err := errors.New("存储响应无效")
	if mayWrite {
		return errors.Join(ErrStorageResultUnknown, err)
	}
	return err
}
