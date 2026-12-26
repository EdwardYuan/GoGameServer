package service_game

import (
	"context"
	"errors"
	"math"
	"strings"

	"GoGameServer/src/config"
	"GoGameServer/src/game"
	"GoGameServer/src/pb"
	"google.golang.org/protobuf/proto"
)

type storageClient struct {
	rpc    *serviceRPC
	target string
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
		gs.store = &storageClient{&gs.rpc, config.StorageTarget}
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

func (c *storageClient) request(ctx context.Context, req *pb.ProfileRequest) (game.Profile, error) {
	var zero game.Profile
	if c.rpc.directory.Candidate("dbserver", c.target) == "" {
		return zero, errors.New("存档服务未就绪")
	}
	data, err := proto.Marshal(req)
	if err != nil {
		return zero, err
	}
	data, err = c.rpc.call(ctx, c.target, pb.InternalProfileRequest, pb.InternalProfileResponse, data)
	if err != nil {
		return zero, err
	}
	var res pb.ProfileResponse
	if proto.Unmarshal(data, &res) != nil || res.PlayerId != req.PlayerId {
		return zero, errors.New("存档响应无效")
	}
	if res.Conflict {
		return zero, game.ErrConflict
	}
	if (res.Revision == 0) != (res.Name == "") || len(res.Name) > 96 ||
		req.Save && (req.ExpectedRevision == math.MaxUint64 || res.Revision != req.ExpectedRevision+1 || res.Name != req.Name) {
		return zero, errors.New("存档响应内容不匹配")
	}
	return game.Profile{Name: res.Name, Revision: res.Revision}, nil
}
