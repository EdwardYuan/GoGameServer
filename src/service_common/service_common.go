package service_common

import (
	"GoGameServer/src/config"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/viper"
)

type Service interface {
	Start() (err error)
	Stop()
	Run()
	LoadConfig(path string) error
}

type ServerCommon struct {
	Name      string         // 服务器名称
	Id        int            // 服务器ID
	CloseChan chan int       // 关闭通道
	SvrTick   *time.Ticker   // 服务器时钟
	closeOnce sync.Once      // 关闭一次
	draining  atomic.Bool    // 正在停止
	metrics   requestMetrics // 请求指标
}

// Draining 表示服务已开始停止受理新请求。
func (s *ServerCommon) Draining() bool { return s.draining.Load() }

// NewServerCommon 创建并初始化一个 ServerCommon 实例
// 参数:
//
//	name - 服务器名称
//	id - 服务器ID
//
// 返回值:
//
//	*ServerCommon - 初始化后的 ServerCommon 指针
func NewServerCommon(name string, id int) *ServerCommon {
	return &ServerCommon{
		Name:      name,
		Id:        id,
		CloseChan: make(chan int, 1),
	}
}

// InitCommon 初始化服务器通用组件
// 该方法会初始化关闭通道、加载配置文件以及服务器时钟
// 参数:
//
//	configPath - 配置文件路径
//
// 返回值:
//
//	error - 如果加载配置失败则返回错误，否则返回nil
func (s *ServerCommon) InitCommon(configPath string) error {
	// 检查并初始化关闭通道
	if s.CloseChan == nil {
		s.CloseChan = make(chan int, 1)
	}
	// 加载配置文件
	if err := s.LoadConfig(configPath); err != nil {
		return err
	}
	// 检查并初始化服务器时钟
	if s.SvrTick == nil {
		s.SvrTick = time.NewTicker(time.Millisecond)
	}
	return nil
}

// Stop 停止服务器通用组件
// 该方法确保服务器的ticker被停止，并且只执行一次停止操作
// 使用sync.Once保证即使多次调用Stop方法也只会执行一次实际的停止逻辑
func (s *ServerCommon) Stop() {
	s.draining.Store(true)
	s.closeOnce.Do(func() {
		if s.SvrTick != nil {
			s.SvrTick.Stop()
		}
		if s.CloseChan != nil {
			close(s.CloseChan)
		}
	})
}

// LoadConfig 只负责把配置读入全局 config，不在这里 fatal。
// 各服务的 Start 根据返回值决定是否启动失败。
func (s *ServerCommon) LoadConfig(path string) error {
	viper.AddConfigPath(".")
	viper.AddConfigPath(path)
	viper.SetConfigName("config")
	viper.SetConfigType("toml")
	err := viper.ReadInConfig()
	if err != nil {
		return err
	}
	config.RabbitUrl = viper.GetString("rabbitmq.url")
	config.GameServerAddr = viper.GetString("gameserver.addr")
	config.GameServerPort = viper.GetString("gameserver.port")
	config.GamePartition = strings.TrimSpace(viper.GetString("gameserver.partition"))
	config.GamePartitions = viper.GetStringSlice("gameserver.partitions")
	config.LoginGateAddr = viper.GetString("logingate.addr")
	config.LoginGatePort = viper.GetString("logingate.port")
	config.GameGateAddr = viper.GetString("gamegate.addr")
	config.GameGatePort = viper.GetString("gamegate.port")
	config.GameGateTarget = strings.TrimSpace(viper.GetString("gamegate.target"))
	config.AuthMode = strings.TrimSpace(viper.GetString("auth.mode"))
	config.LoginTarget = strings.TrimSpace(viper.GetString("auth.target"))
	config.LoginPublicKey = strings.TrimSpace(viper.GetString("auth.public_key"))
	config.DBServiceAddr = viper.GetString("dbserver.addr")
	config.DBServicePort = viper.GetString("dbserver.port")
	config.StorageMode = strings.TrimSpace(viper.GetString("storage.mode"))
	config.StorageTarget = strings.TrimSpace(viper.GetString("storage.target"))
	config.DBBackend = strings.TrimSpace(viper.GetString("dbserver.backend"))
	config.DBPath = strings.TrimSpace(viper.GetString("dbserver.path"))
	config.EtcdUrl = viper.GetString("etcd.endpoints")
	config.ProxyAddr = viper.GetString("proxy.addr")
	config.ProxyPort = viper.GetString("proxy.port")
	// 统一监听和拨号的地址，兼容 addr 已经包含端口的写法。
	if _, port, err := net.SplitHostPort(config.ProxyAddr); err == nil {
		config.ProxyPort = port
	} else if config.ProxyAddr != "" && config.ProxyPort != "" {
		config.ProxyAddr = net.JoinHostPort(strings.Trim(config.ProxyAddr, "[]"), config.ProxyPort)
	}
	return nil
}

func (s *ServerCommon) Start() error {
	return s.InitCommon("./config")
}

//func (s *ServerCommon) Encode(msg lib.Message) (data []byte, err error) {
//	return
//}
//
//func (s *ServerCommon) Decode(data []byte) (msg lib.Message, err error) {
//	head := lib.NewMessageHead()
//	head.Decode(data)
//	err = head.Check()
//
//	lib.Log(zap.ErrorLevel, "Decode Message Data Error: ", err)
//	return
//}
//
//func (s *ServerCommon) HandleMessage(msg lib.Message) {
//	go func() {
//
//	}()
//}
