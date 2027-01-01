package service_db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	// mysqlDSNEnv 和 mysqlExpectedDSNEnv 用于从环境变量读取 MySQL 连接配置。
	mysqlDSNEnv         = "GGS_MYSQL_DSN"
	mysqlExpectedDSNEnv = "GGS_MYSQL_EXPECTED_DSN"
	mysqlSchemaVersion  = 2
	mysqlStartupLimit   = 5 * time.Second
)

//go:embed migrations/0001_player_profiles.sql
var initialMySQLMigration string

//go:embed migrations/0002_write_authority.sql
var writeAuthorityMySQLMigration string

func openMySQLPool(dsn string, migrate bool) (*sql.DB, error) {
	cfg, err := parseMySQLDSN(dsn, mysqlDSNEnv)
	if err != nil {
		return nil, err
	}
	return openMySQLConfig(cfg, migrate)
}

func parseMySQLDSN(dsn, env string) (*mysql.Config, error) {
	if dsn == "" {
		return nil, fmt.Errorf("必须设置 %s", env)
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return nil, fmt.Errorf("%s 无效或未指定数据库", env)
	}
	return cfg, nil
}

func checkMySQLTarget(cfg *mysql.Config, expectedDSN string) error {
	expected, err := parseMySQLDSN(expectedDSN, mysqlExpectedDSNEnv)
	if err != nil {
		return err
	}
	if cfg.Net != expected.Net || cfg.Addr != expected.Addr || cfg.DBName != expected.DBName {
		return errors.New("迁移 DSN 与预期运行数据库不一致")
	}
	return nil
}

func openMySQLConfig(cfg *mysql.Config, migrate bool) (*sql.DB, error) {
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
var errMySQLVersionMissing = errors.New("MySQL schema 缺少版本记录，请检查迁移是否中断")

type mysqlSchemaQueryer interface {
	PingContext(context.Context) error
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readMySQLVersion(ctx context.Context, db mysqlSchemaQueryer) (uint32, error) {
	if err := db.PingContext(ctx); err != nil {
		return 0, mysqlOperationError("连接 MySQL", err)
	}
	var version uint32
	err := db.QueryRowContext(ctx, "SELECT version FROM schema_version WHERE id = 1").Scan(&version)
	switch {
	case mysqlErrorNumber(err) == 1146:
		return 0, errMySQLSchemaMissing
	case errors.Is(err, sql.ErrNoRows):
		return 0, errMySQLVersionMissing
	case err != nil:
		return 0, mysqlOperationError("读取 MySQL schema 版本", err)
	default:
		return version, nil
	}
}

func verifyMySQLProfileTable(ctx context.Context, db mysqlSchemaQueryer) error {
	rows, err := db.QueryContext(ctx, "SELECT player_id, name, revision FROM player_profiles LIMIT 0")
	if err == nil {
		err = rows.Close()
	}
	if err != nil {
		return mysqlOperationError("检查 MySQL 玩家存档表", err)
	}
	return nil
}

func checkMySQLSchema(ctx context.Context, db mysqlSchemaQueryer) error {
	version, err := readMySQLVersion(ctx, db)
	if err != nil {
		return err
	}
	if version != mysqlSchemaVersion {
		return incompatibleMySQLVersion(version)
	}
	if err := verifyMySQLProfileTable(ctx, db); err != nil {
		return err
	}
	return verifyMySQLAuthorityTables(ctx, db)
}

func verifyMySQLAuthorityTables(ctx context.Context, db mysqlSchemaQueryer) error {
	for _, query := range []string{
		"SELECT partition_id, generation, game_instance, process_id, operation_id FROM partition_write_authority LIMIT 0",
		"SELECT player_id, partition_id FROM player_partition_bindings LIMIT 0",
	} {
		rows, err := db.QueryContext(ctx, query)
		if err == nil {
			err = rows.Close()
		}
		if err != nil {
			return mysqlOperationError("检查 MySQL 写入授权表", err)
		}
	}
	return nil
}

func incompatibleMySQLVersion(version uint32) error {
	return fmt.Errorf("MySQL schema 版本不兼容：当前 %d，需要 %d", version, mysqlSchemaVersion)
}

// MigrateMySQL 在部署阶段显式迁移；运行中的 dbserver 不执行 DDL。
func MigrateMySQL(ctx context.Context) error {
	return migrateMySQLWithSettings(ctx, os.LookupEnv)
}

func migrateMySQLWithSettings(ctx context.Context, lookup func(string) (string, bool)) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dsn, _ := lookup(mysqlDSNEnv)
	cfg, err := parseMySQLDSN(dsn, mysqlDSNEnv)
	if err != nil {
		return err
	}
	if expected, set := lookup(mysqlExpectedDSNEnv); set {
		if err := checkMySQLTarget(cfg, expected); err != nil {
			return err
		}
	}
	return migrateMySQLConfig(ctx, cfg)
}

func migrateMySQL(ctx context.Context, dsn string) error {
	cfg, err := parseMySQLDSN(dsn, mysqlDSNEnv)
	if err != nil {
		return err
	}
	return migrateMySQLConfig(ctx, cfg)
}

func migrateMySQLConfig(ctx context.Context, cfg *mysql.Config) error {
	db, err := openMySQLConfig(cfg, true)
	if err != nil {
		return err
	}
	defer db.Close()
	// Returning the dedicated connection must close its MySQL session.
	db.SetMaxIdleConns(0)
	conn, err := db.Conn(ctx)
	if err != nil {
		return mysqlOperationError("连接 MySQL", err)
	}
	defer conn.Close()
	lockName := mysqlMigrationLockName(cfg.DBName)
	if err := acquireMySQLMigrationLock(ctx, conn, lockName); err != nil {
		return err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = conn.ExecContext(releaseCtx, "DO RELEASE_LOCK(?)", lockName)
	}()

	version, err := readMySQLVersion(ctx, conn)
	switch {
	case errors.Is(err, errMySQLSchemaMissing), errors.Is(err, errMySQLVersionMissing):
		// An earlier attempt may have committed DDL without recording v1.
		if _, err := conn.ExecContext(ctx, initialMySQLMigration); err != nil {
			return mysqlOperationError("执行 MySQL 迁移 0001", err)
		}
		if err := verifyMySQLProfileTable(ctx, conn); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_version (id, version) VALUES (1, 1)"); err != nil {
			return mysqlOperationError("执行 MySQL 迁移 0001：写入版本", err)
		}
	case version == 1 && err == nil:
	case err != nil:
		return err
	case version == mysqlSchemaVersion:
		return checkMySQLSchema(ctx, conn)
	default:
		return incompatibleMySQLVersion(version)
	}

	if err := verifyMySQLProfileTable(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, writeAuthorityMySQLMigration); err != nil {
		return mysqlOperationError("执行 MySQL 迁移 0002", err)
	}
	if err := verifyMySQLAuthorityTables(ctx, conn); err != nil {
		return err
	}
	// DDL implicitly commits; a rerun resumes from v1 until both tables exist.
	if _, err := conn.ExecContext(ctx, "UPDATE schema_version SET version = 2 WHERE id = 1 AND version = 1"); err != nil {
		return mysqlOperationError("执行 MySQL 迁移 0002：写入版本", err)
	}
	return checkMySQLSchema(ctx, conn)
}

func mysqlMigrationLockName(database string) string {
	digest := sha256.Sum256([]byte(strings.ToLower(database)))
	return fmt.Sprintf("ggs:migrate:%x", digest[:24])
}

func acquireMySQLMigrationLock(ctx context.Context, conn *sql.Conn, name string) error {
	const operation = "获取 MySQL 迁移锁"
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return mysqlOperationError(operation, err)
		}
		var acquired sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", name).Scan(&acquired); err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			return mysqlOperationError(operation, err)
		}
		if !acquired.Valid || (acquired.Int64 != 0 && acquired.Int64 != 1) {
			return errors.New("获取 MySQL 迁移锁失败：GET_LOCK 返回无效结果")
		}
		if acquired.Int64 == 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return mysqlOperationError(operation, ctx.Err())
		case <-ticker.C:
		}
	}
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
