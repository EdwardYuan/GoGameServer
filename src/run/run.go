package run

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"GoGameServer/src/game/demo"
	"GoGameServer/src/global"
	"GoGameServer/src/lib"
	"GoGameServer/src/service_common"
	"GoGameServer/src/service_db"
	"GoGameServer/src/service_game"
	"GoGameServer/src/service_gate"
	"GoGameServer/src/service_login"
	"GoGameServer/src/service_proxy"
	"go.uber.org/zap"
)

type Server interface {
	service_common.Service
	Ready() bool
	WriteRequestMetrics(io.Writer)
}

type ServiceFactory func(name string, id int) (Server, error)

// StartServer 按现有 CLI 格式启动服务，并在前台等待退出信号。
func StartServer(ctx context.Context, args []string) error {
	return StartServerWithHealth(ctx, args, "")
}

func StartServerWithHealth(ctx context.Context, args []string, healthAddr string) error {
	return StartConfiguredServer(ctx, args, healthAddr, nil)
}

// StartConfiguredServer 允许应用为指定角色提供自己的服务组装方式。
func StartConfiguredServer(ctx context.Context, args []string, healthAddr string, factories map[string]ServiceFactory) error {
	if len(args) != 3 || args[0] != "run" {
		return fmt.Errorf("用法: GoGameServer run <服务类型> <实例编号>")
	}
	serviceType := strings.ToLower(strings.TrimSpace(args[1]))
	serviceIdx, err := strconv.Atoi(args[2])
	if err != nil {
		return fmt.Errorf("无效的实例编号: %w", err)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	serviceName := fmt.Sprintf(serviceType+"_%d", serviceIdx)
	// 初始化全局变量
	var Svr Server
	// 初始化全局变量
	global.Init(serviceName)
	// 获取本地IP地址
	addr := lib.GetLocalIP(lib.IPv4)
	lib.SugarLogger.Info("IP address: " + addr)
	// 将IP地址映射到服务器名称
	global.ServerMap.MapAddrToServerName(addr, serviceType, serviceName)
	// 记录服务启动日志
	lib.Log(zap.InfoLevel, "starting "+serviceType, nil)
	// 根据服务类型创建对应的服务实例
	if factory := factories[serviceType]; factory != nil {
		Svr, err = factory(serviceName, serviceIdx)
		if err != nil {
			return fmt.Errorf("组装 %s: %w", serviceName, err)
		}
	} else {
		switch serviceType {
		case "game":
			server := service_game.NewGameServer(serviceName, serviceIdx)
			if err := demo.Register(server); err != nil {
				return fmt.Errorf("注册 %s 的业务处理器: %w", serviceName, err)
			}
			if err := server.EnableSessions(demo.VerifyLocalPlayer, nil); err != nil {
				return fmt.Errorf("启用 %s 的玩家会话: %w", serviceName, err)
			}
			Svr = server
		case "login":
			Svr = service_login.NewServer(serviceName, serviceIdx)
		case "dbserver":
			Svr = service_db.NewServiceDB(serviceName, serviceIdx)
		case "gate":
			Svr = service_gate.NewServiceGate(serviceName, serviceIdx)
		case "proxy":
			Svr = service_proxy.NewServiceProxy(serviceName, serviceIdx)
		default:
			return fmt.Errorf("未知服务类型: %s", serviceType)
		}
	}
	probe, err := startProbe(ctx, healthAddr, Svr.Ready, func(w io.Writer) {
		Svr.WriteRequestMetrics(w)
		if queue, ok := Svr.(interface{ QueueDepth() int }); ok {
			fmt.Fprintf(w, "# TYPE ggs_queue_depth gauge\nggs_queue_depth %d\n", queue.QueueDepth())
		}
		if connections, ok := Svr.(interface{ ConnectionCount() int }); ok {
			fmt.Fprintf(w, "# TYPE ggs_connections gauge\nggs_connections %d\n", connections.ConnectionCount())
		}
	})
	if err != nil {
		return err
	}
	defer probe.stop()
	defer Svr.Stop()
	if err := Svr.Start(); err != nil {
		return fmt.Errorf("启动 %s: %w", serviceName, err)
	}
	probe.started.Store(true)
	fmt.Printf("%s service %s started\n", global.ProjectName, serviceName)
	<-ctx.Done()
	return nil
}
