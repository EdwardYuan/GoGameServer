package service_login

import (
	"encoding/json"
	"fmt"
	"sync"

	"GoGameServer/src/config"
	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/global"
	"GoGameServer/src/lib"
	"GoGameServer/src/service_common"

	"github.com/panjf2000/ants/v2"
	"github.com/streadway/amqp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/proto"
)

type LoginGate struct {
	*service_common.ServerCommon                      // 服务器通用
	workPool                     *ants.Pool           // 工作池
	Rabbit                       *lib.RabbitClient    // RabbitMQ 客户端
	err                          error                // 错误
	deliveries                   <-chan amqp.Delivery // 消息
	stopOnce                     sync.Once            // 停止一次
}

func NewLoginGate(_name string, id int) *LoginGate {
	pool, err := ants.NewPool(global.DefaultPoolSize)
	lib.FatalOnError(err, "LoginGate Make Pool Error")
	return &LoginGate{
		ServerCommon: service_common.NewServerCommon(_name, id),
		workPool:     pool,
		Rabbit:       lib.NewRabbitClient(),
	}
}

func (lg *LoginGate) Error() string {
	if lg.err != nil {
		lib.SugarLogger.Error(lg.err)
		return "LoginGate Error"
	}
	return ""
}

func (lg *LoginGate) Stop() {
	lg.stopOnce.Do(func() {
		lg.ServerCommon.Stop()
		if lg.Rabbit != nil {
			lg.Rabbit.Stop()
		}
		if lg.workPool != nil {
			lg.workPool.Release()
		}
		lib.SugarLogger.Infof("LoginGate %d Closed.", lg.Id)
	})
}

func (lg *LoginGate) Start() (err error) {
	if err = lg.ServerCommon.Start(); err != nil {
		return err
	}
	if lg.Rabbit == nil {
		lg.Rabbit = lib.NewRabbitClient()
	}
	err = lg.Rabbit.Start(config.RabbitUrl, "exchange", "queue", "fanout")
	if err != nil {
		return err
	}
	lg.deliveries, err = lg.Rabbit.SimpleConsume("queue", "")
	if err != nil {
		return err
	}
	// conn, err := net.Dial("tcp", config.GameServerAddr+config.GameServerPort)
	// lib.FatalOnError(err, "logingate connect to gameserver error")
	// if conn != nil {
	//	conn.Write([]byte("Hello GameServer."))
	// }
	// defer conn.Close()
	go lg.Run()
	return err
}

func (lg *LoginGate) Run() {
	for {
		select {
		case msg, ok := <-lg.deliveries:
			if !ok {
				lg.Stop()
				return
			}
			lg.handleDelivery(msg)
		case <-lg.CloseChan:
			lg.Stop()
			return
		}
	}
}

func (lg *LoginGate) LoadConfig(path string) error {
	return lg.ServerCommon.LoadConfig(path)
}

// handleDelivery 演示如何按 Content-Type 解码 AMQP 消息并确认投递。
// JSON 和 Protobuf 分支使用 Person 作为示例载荷，只记录解码结果。
// 登录凭证校验和票据签发由 server.go 中的 Server 负责。
func (lg *LoginGate) handleDelivery(msg amqp.Delivery) {
	switch msg.ContentType {
	case "json":
		type Person struct {
			Id    int
			Name  string
			Email string
		}
		var p Person
		if err := json.Unmarshal(msg.Body, &p); err != nil {
			lib.Log(zapcore.DebugLevel, "json unmarshal msg error", err)
		}
		lib.Log(zapcore.DebugLevel, fmt.Sprintln(p), nil)
	case "protobuf":
		// Protobuf 分支复用游戏协议中的 Person 作为示例载荷。
		var p1 gamepb.Person
		if err := proto.Unmarshal(msg.Body, &p1); err != nil {
			lib.Log(zapcore.DebugLevel, "proto unmarshal msg error", err)
		}
		lib.Log(zapcore.DebugLevel, fmt.Sprintln(&p1), nil)
	default:
		lib.Log(zap.DebugLevel, "nothing", nil)
	}
	if err := msg.Ack(false); err != nil {
		lib.LogIfError(err, "LoginGate ack message error")
	}
}
