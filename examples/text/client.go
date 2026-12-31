package text

import (
	"context"

	"GoGameServer/src/service_game"
)

// NormalizeText 从工作协程调用文本示例服务；Rejection 非空表示业务拒绝。
func NormalizeText(ctx context.Context, game *service_game.GameServer, req *TextNormalizeRequest) (*TextNormalizeResponse, error) {
	res := new(TextNormalizeResponse)
	if err := game.CallBusiness(ctx, Service, NormalizeOperation, req, res); err != nil {
		return nil, err
	}
	return res, nil
}
