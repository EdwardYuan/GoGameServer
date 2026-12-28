package service_db

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMySQLMigrationEnvFile(t *testing.T) {
	const dsn = "migrator:p#a=$ss@tcp(127.0.0.1)/players?timeout=2s"
	t.Setenv(mysqlDSNEnv, "ambient-user:ambient-secret@/players")
	t.Setenv(mysqlExpectedDSNEnv, "invalid")
	for _, tc := range []struct {
		name, content, wantError string
	}{
		{"literal values", "# MySQL\r\n\r\nGGS_MYSQL_DSN=" + dsn + "\r\n", ""},
		{"target mismatch", "GGS_MYSQL_DSN=" + dsn + "\nGGS_MYSQL_EXPECTED_DSN=/other", "不一致"},
		{"no environment fallback", "# Missing migration DSN", mysqlDSNEnv},
		{"duplicate", "GGS_MYSQL_DSN=" + dsn + "\nGGS_MYSQL_DSN=" + dsn, "第 2 行重复"},
		{"bad line", "GGS_MYSQL_DSN=" + dsn + "\n" + dsn, "第 2 行无效"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "migration.env")
			if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" {
				checkMySQLTargetError(t, MigrateMySQLFromEnvFile(t.Context(), path), tc.wantError, dsn, "p#a=$ss", "ambient-secret")
				return
			}
			settings, err := readMySQLMigrationEnvFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if settings[mysqlDSNEnv] != dsn || len(settings) != 1 {
				t.Fatal("配置文件未原样读取 DSN")
			}
		})
	}
}
