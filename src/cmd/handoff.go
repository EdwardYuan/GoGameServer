package cmd

import (
	"context"
	"encoding/json"
	"time"

	"GoGameServer/src/service_common"
	"GoGameServer/src/service_db"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func init() {
	var endpoint string
	var timeout, drain time.Duration
	var expected uint64
	var instance, process string
	var metrics bool
	handoff := &cobra.Command{Use: "handoff", Short: "发起、查询或恢复分区写入权交接"}
	handoff.PersistentFlags().StringVar(&endpoint, "etcd", "", "交接的 etcd endpoint（默认读取配置）")
	handoff.PersistentFlags().DurationVar(&timeout, "timeout", 30*time.Second, "本次命令超时；超时后可恢复")
	handoff.PersistentFlags().BoolVar(&metrics, "metrics", false, "将本次命令的 Prometheus 阶段指标写到 stderr")
	run := func(action string) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			address := endpoint
			if address == "" {
				if err := initConfig(); err != nil {
					return err
				}
				address = viper.GetString("etcd.endpoints")
			}
			controller, err := service_db.OpenHandoffController(ctx, address)
			if err != nil {
				return err
			}
			defer controller.Close()
			if metrics {
				defer controller.WriteMetrics(cmd.ErrOrStderr())
			}
			partition, id := args[0], ""
			if len(args) == 2 {
				id = args[1]
			}
			switch action {
			case "start":
				err = controller.Start(ctx, partition, id, expected, service_common.GameWriter{Instance: instance, Process: process}, drain)
			case "resume":
				err = controller.Recover(ctx, partition, id)
			}
			if err != nil {
				return err
			}
			status, err := controller.Status(ctx, partition, id)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(status)
		}
	}
	start := &cobra.Command{Use: "start <分区> <操作ID>", Args: cobra.ExactArgs(2), RunE: run("start")}
	start.Flags().Uint64Var(&expected, "expected-generation", 0, "当前 MySQL 写入代次")
	start.Flags().StringVar(&instance, "target", "", "待命 Game 实例")
	start.Flags().StringVar(&process, "process", "", "待命 Game 的十六进制启动标识")
	start.Flags().DurationVar(&drain, "drain-timeout", 5*time.Second, "等待旧 Game 摘流的上限")
	handoff.AddCommand(start,
		&cobra.Command{Use: "status <分区> [操作ID]", Args: cobra.RangeArgs(1, 2), RunE: run("status")},
		&cobra.Command{Use: "resume <分区> <操作ID>", Args: cobra.ExactArgs(2), RunE: run("resume")})
	rootCmd.AddCommand(handoff)
}
