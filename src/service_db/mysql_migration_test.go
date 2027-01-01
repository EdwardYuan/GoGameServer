package service_db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"GoGameServer/src/pb"
)

func TestMySQLMigrationTarget(t *testing.T) {
	const source = "source-user:source-secret@tcp(127.0.0.1:3306)/players"
	for _, tc := range []struct {
		name, expected, errorText string
	}{
		{"different credentials and options", "other-user:other-secret@tcp(127.0.0.1:3306)/players?timeout=2s", ""},
		{"default protocol and address", "other-user:other-secret@/players", ""},
		{"default address", "tcp/players", ""},
		{"default port", "tcp(127.0.0.1)/players", ""},
		{"database", "tcp(127.0.0.1)/Players", "不一致"},
		{"host", "tcp(localhost)/players", "不一致"},
		{"port", "tcp(127.0.0.1:3307)/players", "不一致"},
		{"protocol", "unix(/tmp/mysql.sock)/players", "不一致"},
		{"empty", "", mysqlExpectedDSNEnv},
		{"missing database", "other-user:other-secret@tcp(127.0.0.1)/", mysqlExpectedDSNEnv},
		{"malformed", "other-user:other-secret@tcp(127.0.0.1/players", mysqlExpectedDSNEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(mysqlDSNEnv, source)
			t.Setenv(mysqlExpectedDSNEnv, tc.expected)
			cfg, err := parseMySQLDSN(source, mysqlDSNEnv)
			if err != nil {
				t.Fatal(err)
			}
			err = checkMySQLTarget(cfg, tc.expected)
			if tc.errorText == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			checkMySQLTargetError(t, MigrateMySQL(t.Context()), tc.errorText, source, tc.expected)
			checkMySQLTargetError(t, err, tc.errorText, source, tc.expected)
		})
	}
	for _, invalid := range []string{"", "source-user:source-secret@tcp/", "source-user:source-secret@tcp("} {
		t.Setenv(mysqlDSNEnv, invalid)
		checkMySQLTargetError(t, MigrateMySQL(t.Context()), mysqlDSNEnv, invalid)
	}
}

func checkMySQLTargetError(t *testing.T, err error, want string, dsns ...string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatal("未返回预期的 DSN 校验错误")
	}
	for _, secret := range append(dsns, "source-user", "source-secret", "other-user", "other-secret") {
		if secret != "" && strings.Contains(err.Error(), secret) {
			t.Fatal("DSN 校验错误泄露了连接信息")
		}
	}
}

func TestMySQLMigrationLockName(t *testing.T) {
	name := mysqlMigrationLockName("players")
	if len(name) > 64 || name != mysqlMigrationLockName("PLAYERS") || name == mysqlMigrationLockName("other") {
		t.Fatalf("迁移锁名称无效：%q", name)
	}
}

func TestMySQLMigration(t *testing.T) {
	t.Run("target mismatch", func(t *testing.T) {
		migration, runtime := newMySQLTestDatabase(t), newMySQLTestDatabase(t)
		t.Setenv(mysqlDSNEnv, migration)
		t.Setenv(mysqlExpectedDSNEnv, runtime)
		checkMySQLTargetError(t, MigrateMySQL(t.Context()), "不一致", migration, runtime)
		assertMySQLMigrationEmpty(t, openMySQLMigrationTestDB(t, migration))
		assertMySQLMigrationEmpty(t, openMySQLMigrationTestDB(t, runtime))
	})
	for _, tc := range []struct {
		name           string
		holderMigrates bool
	}{
		{"wait before creating tables", false},
		{"recheck after waiting", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := newMySQLTestDatabase(t)
			db := openMySQLMigrationTestDB(t, dsn)
			holder, name := holdMySQLMigrationTestLock(t, db, dsn)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- migrateMySQL(ctx, dsn) }()
			select {
			case err := <-result:
				t.Fatalf("持锁期间迁移提前返回：%v", err)
			case <-time.After(200 * time.Millisecond):
			}
			assertMySQLMigrationEmpty(t, db)
			// 模拟前一个持锁进程在等待期间完成迁移。
			if tc.holderMigrates {
				if _, err := holder.ExecContext(ctx, initialMySQLMigration+`
					INSERT INTO schema_version (id, version) VALUES (1, 1);`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := holder.ExecContext(ctx, "DO RELEASE_LOCK(?)", name); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			assertMySQLMigrationComplete(t, db)
		})
	}
	for _, tc := range []struct {
		name, ddl string
	}{
		{"interrupted first table", strings.SplitN(initialMySQLMigration, ";", 2)[0]},
		{"interrupted before v1 marker", initialMySQLMigration},
		{"v1 upgrade interrupted during v2 DDL", initialMySQLMigration +
			"INSERT INTO schema_version (id, version) VALUES (1, 1);" +
			strings.SplitN(writeAuthorityMySQLMigration, ";", 2)[0] + ";"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := newMySQLTestDatabase(t)
			db := openMySQLMigrationTestDB(t, dsn)
			ctx := t.Context()
			if _, err := db.ExecContext(ctx, tc.ddl); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "INSERT INTO player_profiles VALUES ('existing', '原名', 7)"); err != nil {
				t.Fatal(err)
			}
			if err := checkMySQLSchema(ctx, db); err == nil {
				t.Fatal("未完成迁移时不得启动")
			}
			for range 2 {
				if err := migrateMySQL(ctx, dsn); err != nil {
					t.Fatal(err)
				}
			}
			assertMySQLMigrationComplete(t, db)
			var revision uint64
			if err := db.QueryRowContext(ctx, "SELECT revision FROM player_profiles WHERE player_id = 'existing'").Scan(&revision); err != nil || revision != 7 {
				t.Fatalf("迁移应保留 v1 存档，revision=%d: %v", revision, err)
			}
		})
	}
	t.Run("v1 upgrade and write authority", func(t *testing.T) {
		dsn := newMySQLTestDatabase(t)
		db := openMySQLMigrationTestDB(t, dsn)
		ctx := t.Context()
		if _, err := db.ExecContext(ctx, initialMySQLMigration+`
			INSERT INTO schema_version VALUES (1, 1);
			INSERT INTO player_profiles VALUES ('alice', 'Alice', 7);`); err != nil {
			t.Fatal(err)
		}
		if err := migrateMySQL(ctx, dsn); err != nil {
			t.Fatal(err)
		}
		assertMySQLMigrationComplete(t, db)
		if _, err := db.ExecContext(ctx, `
			INSERT INTO partition_write_authority VALUES
				('west', 1, 'game_1', 'west-process-001', 'init-west'),
				('east', 1, 'game_1', 'west-process-001', 'init-east');
			INSERT INTO player_partition_bindings VALUES ('alice', 'west');`); err != nil {
			t.Fatal(err)
		}
		store := &mysqlStore{db: db}
		for _, tc := range []struct {
			name, player, partition, instance, process string
			generation                                 uint64
			allowed                                    bool
		}{
			{"authorized", "alice", "west", "game_1", "west-process-001", 1, true},
			{"wrong partition even with valid owner", "alice", "east", "game_1", "west-process-001", 1, false},
			{"wrong instance", "alice", "west", "game_2", "west-process-001", 1, false},
			{"same name restarted", "alice", "west", "game_1", "west-process-002", 1, false},
			{"no trusted process identity", "alice", "west", "game_1", "", 1, false},
			{"unbound player", "bob", "west", "game_1", "west-process-001", 1, false},
			{"wrong generation", "alice", "west", "game_1", "west-process-001", 2, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				allowed, err := store.checkPlayerWriteAuthority(t.Context(),
					&pb.ProtoInternal{Src: tc.instance, GameProcessId: []byte(tc.process)},
					&pb.ProfileRequest{PlayerId: tc.player, AuthorityCheck: &pb.WriteAuthorityCheck{
						Partition: tc.partition, Generation: tc.generation,
					}})
				if err != nil || allowed != tc.allowed {
					t.Fatalf("授权结果 = %t, err = %v，预期 %t", allowed, err, tc.allowed)
				}
			})
		}
	})
	t.Run("timeout", func(t *testing.T) {
		dsn := newMySQLTestDatabase(t)
		db := openMySQLMigrationTestDB(t, dsn)
		holder, name := holdMySQLMigrationTestLock(t, db, dsn)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if err := migrateMySQL(ctx, dsn); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("预期迁移等待超时：%v", err)
		}
		assertMySQLMigrationEmpty(t, db)
		var held bool
		if err := holder.QueryRowContext(t.Context(), "SELECT IS_USED_LOCK(?) = CONNECTION_ID()", name).Scan(&held); err != nil || !held {
			t.Fatalf("测试会话应仍持有锁：%v", err)
		}
	})
	t.Run("concurrent initialization", func(t *testing.T) {
		dsn := newMySQLTestDatabase(t)
		db := openMySQLMigrationTestDB(t, dsn)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		start, result := make(chan struct{}), make(chan error, 3)
		for range cap(result) {
			go func() {
				<-start
				result <- migrateMySQL(ctx, dsn)
			}()
		}
		close(start)
		for range cap(result) {
			if err := <-result; err != nil {
				t.Error(err)
			}
		}
		assertMySQLMigrationComplete(t, db)
	})
}

func openMySQLMigrationTestDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := openMySQLPool(dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func holdMySQLMigrationTestLock(t *testing.T, db *sql.DB, dsn string) (*sql.Conn, string) {
	t.Helper()
	cfg, err := parseMySQLDSN(dsn, mysqlDSNEnv)
	if err != nil {
		t.Fatal(err)
	}
	name := mysqlMigrationLockName(cfg.DBName)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = conn.ExecContext(ctx, "DO RELEASE_LOCK(?)", name)
		conn.Close()
	})
	if err := acquireMySQLMigrationLock(t.Context(), conn, name); err != nil {
		t.Fatal(err)
	}
	return conn, name
}

func assertMySQLMigrationEmpty(t *testing.T, db *sql.DB) {
	t.Helper()
	var count int
	err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = DATABASE() AND table_name IN ('player_profiles', 'schema_version')`).Scan(&count)
	if err != nil || count != 0 {
		t.Fatalf("预期没有迁移表，实际 %d 个：%v", count, err)
	}
}

func assertMySQLMigrationComplete(t *testing.T, db *sql.DB) {
	t.Helper()
	if err := checkMySQLSchema(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM schema_version").Scan(&count); err != nil || count != 1 {
		t.Fatalf("预期一条版本记录，实际 %d 条：%v", count, err)
	}
}
