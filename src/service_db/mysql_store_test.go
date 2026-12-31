package service_db

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"math"
	"os"
	"testing"

	"GoGameServer/src/game"
	"github.com/go-sql-driver/mysql"
)

func newMySQLTestDatabase(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("GOGAMESERVER_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("未设置 GOGAMESERVER_TEST_MYSQL_DSN")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("GOGAMESERVER_TEST_MYSQL_DSN 格式错误")
	}
	// 每次创建独立测试库，绝不修改 DSN 中指定的库。
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	dbName := "ggs_test_" + rand.Text()
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE `"+dbName+"`"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE `" + dbName + "`"); err != nil {
			t.Error(err)
		}
	})

	cfg.DBName = dbName
	return cfg.FormatDSN()
}

func TestMySQLStore(t *testing.T) {
	dsn := newMySQLTestDatabase(t)
	if s, err := openMySQLStore(t.Context(), dsn); !errors.Is(err, errMySQLSchemaMissing) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("空库应拒绝启动: %v", err)
	}
	for range 2 {
		if err := migrateMySQL(t.Context(), dsn); err != nil {
			t.Fatal(err)
		}
	}
	open := func() (*mysqlStore, error) {
		return openMySQLStore(t.Context(), dsn)
	}

	t.Run("contract", func(t *testing.T) {
		testProfileStoreContract(t, func() (profileStore, error) {
			return open()
		})
	})
	store, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	t.Run("concurrent", func(t *testing.T) {
		testMySQLConcurrentSaves(t, store)
	})
	t.Run("binary_keys", func(t *testing.T) {
		ctx := t.Context()
		keys := []string{"key", "Key", "kéy", "key ", "key\x00"}
		for _, key := range keys {
			if _, err := store.Save(ctx, key, 0, key+"🕹️"); err != nil {
				t.Fatalf("save %q: %v", key, err)
			}
		}
		for _, key := range keys {
			want := game.Profile{Name: key + "🕹️", Revision: 1}
			if got, err := store.Load(ctx, key); err != nil || got != want {
				t.Fatalf("load %q: got %+v, err %v; want %+v", key, got, err, want)
			}
		}
	})
	t.Run("unsigned_revision", func(t *testing.T) {
		ctx := t.Context()
		const expected uint64 = math.MaxUint64 - 1
		if _, err := store.db.ExecContext(ctx,
			"INSERT INTO player_profiles (player_id, name, revision) VALUES (?, ?, ?)",
			[]byte("unsigned"), "旧名", expected); err != nil {
			t.Fatal(err)
		}
		want := game.Profile{Name: "新名", Revision: math.MaxUint64}
		if got, err := store.Save(ctx, "unsigned", expected, want.Name); err != nil || got != want {
			t.Fatal(got, err)
		}
		if got, err := store.Load(ctx, "unsigned"); err != nil || got != want {
			t.Fatal(got, err)
		}
		if _, err := store.Save(ctx, "unsigned", want.Revision, "溢出"); err == nil {
			t.Fatal("接受了会使版本溢出的写入")
		}
	})
	t.Run("rollback", func(t *testing.T) {
		ctx := t.Context()
		want, err := store.Save(ctx, "rollback", 0, "原名")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER reject_profile_update
			AFTER UPDATE ON player_profiles FOR EACH ROW
			SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'test update failure'`); err != nil {
			t.Fatal(err)
		}
		_, err = store.Save(ctx, "rollback", want.Revision, "未提交")
		var dbErr *mysql.MySQLError
		if !errors.As(err, &dbErr) || dbErr.SQLState != [5]byte{'4', '5', '0', '0', '0'} {
			t.Fatalf("预期触发器拒绝更新，收到 %v", err)
		}
		if got, err := store.Load(ctx, "rollback"); err != nil || got != want {
			t.Fatal(got, err)
		}
	})
	t.Run("incompatible_schema", func(t *testing.T) {
		if _, err := store.db.ExecContext(t.Context(), "UPDATE schema_version SET version = ? WHERE id = 1", mysqlSchemaVersion+1); err != nil {
			t.Fatal(err)
		}
		if s, err := openMySQLStore(t.Context(), dsn); err == nil {
			s.Close()
			t.Fatal("不兼容版本应拒绝启动")
		}
		if err := migrateMySQL(t.Context(), dsn); err == nil {
			t.Fatal("迁移不得覆盖不兼容版本")
		}
	})
}

func testMySQLConcurrentSaves(t *testing.T, store profileStore) {
	t.Helper()
	ctx := t.Context()
	const id = "concurrent"
	for _, expected := range []uint64{0, 1} {
		type result struct {
			profile game.Profile
			err     error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		for _, name := range []string{"甲", "乙"} {
			go func() {
				<-start
				p, err := store.Save(ctx, id, expected, name)
				results <- result{profile: p, err: err}
			}()
		}
		close(start)
		winner, loser := <-results, <-results
		if winner.err != nil {
			winner, loser = loser, winner
		}
		if winner.err != nil || !errors.Is(loser.err, game.ErrConflict) || winner.profile.Revision != expected+1 {
			t.Fatalf("版本 %d: winner=%+v loser=%+v", expected, winner, loser)
		}
		if got, err := store.Load(ctx, id); err != nil || got != winner.profile {
			t.Fatal(got, err)
		}
		if got, err := store.Save(ctx, id, expected, winner.profile.Name); err != nil || got != winner.profile {
			t.Fatal(got, err)
		}
	}
}
