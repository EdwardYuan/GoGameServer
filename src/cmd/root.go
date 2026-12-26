/*
Copyright © 2021 NAME HERE <EMAIL ADDRESS>

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package cmd

import (
	"GoGameServer/src/run"
	"fmt"
	"log"
	"os"
	"runtime/pprof"

	"github.com/spf13/cobra"

	homedir "github.com/mitchellh/go-homedir"
	"github.com/spf13/viper"
)

var cfgFile string
var cpuprofile string
var healthAddr string

// rootCmd 表示在没有子命令时被调用的基础命令
var rootCmd = &cobra.Command{
	Use:   "run",
	Short: "A brief description of your application",
	Long: `A longer description that spans multiple lines and likely contains
examples and usage of using your application. For example:

Cobra is a CLI library for Go that empowers applications.
This application is a tool to generate the needed files
to quickly create a Cobra application.`,
	// 如果应用有关联的 action，
	// 请取消下面这行的注释：
	RunE: func(cmd *cobra.Command, args []string) error {
		// 显式指定的配置必须可读，避免部署时误用空配置启动。
		if err := initConfig(); err != nil && cmd.Flags().Changed("config") {
			return fmt.Errorf("读取配置 %q: %w", cfgFile, err)
		}
		if cpuprofile != "" {
			f, err := os.Create(cpuprofile)
			if err != nil {
				log.Fatal(err)
			}
			pprof.StartCPUProfile(f)
			defer pprof.StopCPUProfile()
		}
		return run.StartServerWithHealth(cmd.Context(), args, healthAddr)
	},
}

// Execute 将所有子命令添加到 rootCmd 并正确设置标志。
// 该函数由 main.main() 调用，且只需对 rootCmd 执行一次。
func Execute() {
	cobra.CheckErr(rootCmd.Execute())
}

func init() {
	// 在这里定义标志和配置设置。
	// Cobra 支持持久标志，如果在此处定义，
	// 它们将对整个应用全局有效。

	//rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is $HOME/.run.yaml)")
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "config/config.toml", "配置文件路径")

	rootCmd.PersistentFlags().StringVar(&cpuprofile, "cpuprofile", "gogameserver.prof", "--cpuprofile=string")
	rootCmd.PersistentFlags().StringVar(&healthAddr, "health-addr", "", "HTTP 探针监听地址（默认关闭）")
	viper.BindPFlag("cpuprofile", rootCmd.PersistentFlags().Lookup("cpuprofile"))
	// Cobra 还支持仅在直接调用该命令时才运行的本地标志。
	rootCmd.Flags().BoolP("toggle", "t", false, "Help message for toggle")
}

// initConfig 读取配置文件，并在设置时读取环境变量。
func initConfig() error {
	if cfgFile != "" {
		// 使用标志指定的配置文件。
		viper.SetConfigFile(cfgFile)
	} else {
		// 查找用户主目录。
		home, err := homedir.Dir()
		if err != nil {
			return err
		}

		// 在主目录中搜索名为 ".run" 的配置（不带扩展名）。
		viper.AddConfigPath(home)
		viper.SetConfigName(".run")
	}

	viper.AutomaticEnv() // 读取匹配的环境变量

	// 如果找到配置文件，则读取它。
	if err := viper.ReadInConfig(); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Using config file:", viper.ConfigFileUsed())
	return nil
}
