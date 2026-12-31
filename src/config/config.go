package config

var (
	RabbitUrl         string   // RabbitMQ 连接 URL
	GameServerAddr    string   // Game 服务器地址
	GameServerPort    string   // Game 服务器端口
	GamePartition     string   // 当前分区
	GamePartitions    []string // 分区列表
	LoginGateAddr     string   // Login 网关地址
	LoginGatePort     string   // Login 网关端口
	GameGateAddr      string   // Game 网关地址
	GameGatePort      string   // Game 网关端口
	GameGateTarget    string   // Game 网关目标
	AuthMode          string   // 认证模式
	LoginTarget       string   // Login 目标
	LoginPublicKey    string   // Login 公钥
	EtcdUrl           string   // etcd 连接 URL
	DBServiceAddr     string   // DB 服务地址
	DBServicePort     string   // DB 服务端口
	StorageMode       string   // 存储模式
	StorageTarget     string   // 存储目标
	DBBackend         string   // DB 后端
	DBPath            string   // DB 路径
	ProxyAddr         string   // Proxy 地址
	ProxyPort         string   // Proxy 端口
	ProxyForGamesAddr string   // Proxy 用于 Game 的地址
)
