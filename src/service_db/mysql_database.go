package service_db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	mysqlDSNEnv        = "GGS_MYSQL_DSN"
	mysqlSchemaVersion = 1
	mysqlStartupLimit  = 5 * time.Second
)

//go:embed migrations/0001_player_profiles.sql
var initialMySQLMigration string

func openMySQLPool(dsn string, migrate bool) (*sql.DB, error) {
	if dsn == "" {
		return nil, errors.New("必须设置 GGS_MYSQL_DSN")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return nil, errors.New("GGS_MYSQL_DSN 无效或未指定数据库")
	}
	// 驱动诊断可能包含服务端原始消息，部署日志只保留错误阶段和编号。
	cfg.Logger = log.New(io.Discard, "", 0)
	cfg.MultiStatements = migrate
	if cfg.Timeout == 0 {
		cfg.Timeout = mysqlStartupLimit
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = mysqlStartupLimit
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = mysqlStartupLimit
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, errors.New("GGS_MYSQL_DSN 无法创建连接")
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(5 * time.Minute)
	return db, nil
}

func openMySQLStore(ctx context.Context, dsn string) (*mysqlStore, error) {
	db, err := openMySQLPool(dsn, false)
	if err != nil {
		return nil, err
	}
	if err := checkMySQLSchema(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return &mysqlStore{db: db}, nil
}

var errMySQLSchemaMissing = errors.New("MySQL schema 未迁移，请先执行 GoGameServer migrate")

func readMySQLVersion(ctx context.Context, db *sql.DB) (uint32, error) {
	if err := db.PingContext(ctx); err != nil {
		return 0, mysqlOperationError("连接 MySQL", err)
	}
	var version uint32
	err := db.QueryRowContext(ctx, "SELECT version FROM schema_version WHERE id = 1").Scan(&version)
	switch {
	case mysqlErrorNumber(err) == 1146:
		return 0, errMySQLSchemaMissing
	case errors.Is(err, sql.ErrNoRows):
		return 0, errors.New("MySQL schema 缺少版本记录，请检查迁移是否中断")
	case err != nil:
		return 0, mysqlOperationError("读取 MySQL schema 版本", err)
	default:
		return version, nil
	}
}

func verifyMySQLSchema(ctx context.Context, db *sql.DB, version uint32) error {
	if version != mysqlSchemaVersion {
		return fmt.Errorf("MySQL schema 版本不兼容：当前 %d，需要 %d", version, mysqlSchemaVersion)
	}
	rows, err := db.QueryContext(ctx, "SELECT player_id, name, revision FROM player_profiles LIMIT 0")
	if err == nil {
		err = rows.Close()
	}
	if err != nil {
		return mysqlOperationError("检查 MySQL 玩家存档表", err)
	}
	return nil
}

func checkMySQLSchema(ctx context.Context, db *sql.DB) error {
	version, err := readMySQLVersion(ctx, db)
	if err != nil {
		return err
	}
	return verifyMySQLSchema(ctx, db, version)
}

// MigrateMySQL 在部署阶段显式迁移；运行中的 dbserver 不执行 DDL。
func MigrateMySQL(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return migrateMySQL(ctx, os.Getenv(mysqlDSNEnv))
}

func migrateMySQL(ctx context.Context, dsn string) error {
	db, err := openMySQLPool(dsn, true)
	if err != nil {
		return err
	}
	defer db.Close()
	version, err := readMySQLVersion(ctx, db)
	if err == nil {
		return verifyMySQLSchema(ctx, db, version)
	}
	if !errors.Is(err, errMySQLSchemaMissing) {
		return err
	}
	if _, err := db.ExecContext(ctx, initialMySQLMigration); err != nil {
		return mysqlOperationError("执行 MySQL 迁移 0001", err)
	}
	return checkMySQLSchema(ctx, db)
}

func mysqlErrorNumber(err error) uint16 {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number
	}
	return 0
}

func mysqlOperationError(operation string, err error) error {
	if number := mysqlErrorNumber(err); number != 0 {
		return fmt.Errorf("%s失败（MySQL 错误 %d）", operation, number)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s失败: %w", operation, context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s失败: %w", operation, context.Canceled)
	}
	return fmt.Errorf("%s失败（%T）", operation, err)
}
