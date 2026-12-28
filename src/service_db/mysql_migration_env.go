package service_db

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// MigrateMySQLFromEnvFile 从指定文件读取迁移配置，不修改进程环境。
func MigrateMySQLFromEnvFile(ctx context.Context, path string) error {
	settings, err := readMySQLMigrationEnvFile(path)
	if err != nil {
		return err
	}
	return migrateMySQLWithSettings(ctx, func(key string) (string, bool) {
		value, set := settings[key]
		return value, set
	})
}

func readMySQLMigrationEnvFile(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("无法打开 MySQL 迁移环境变量文件")
	}
	defer file.Close()

	settings := make(map[string]string)
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimLeft(scanner.Text(), " \t")
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		key, value, ok := strings.Cut(text, "=")
		key = strings.TrimSpace(key)
		if !ok || (key != mysqlDSNEnv && key != mysqlExpectedDSNEnv) {
			return nil, fmt.Errorf("MySQL 迁移环境变量文件第 %d 行无效：请使用受支持的变量名和 KEY=VALUE 格式", line)
		}
		if _, exists := settings[key]; exists {
			return nil, fmt.Errorf("MySQL 迁移环境变量文件第 %d 行重复设置 %s", line, key)
		}
		settings[key] = value
	}
	if scanner.Err() != nil {
		return nil, errors.New("无法读取 MySQL 迁移环境变量文件")
	}
	return settings, nil
}
