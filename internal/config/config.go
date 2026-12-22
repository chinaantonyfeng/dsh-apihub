package config

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

// Config 全局配置，从命令行参数与配置文件读取。
type Config struct {
	Addr     string `json:"addr"`      // 监听地址，如 127.0.0.1:3111
	DBPath   string `json:"db_path"`   // SQLite 库路径
	KeyFile  string `json:"key_file"`  // AES 密钥文件
	AdminTok string `json:"admin_tok"` // 管理令牌（/admin/api/* 用）
	LogLevel string `json:"log_level"`
}

// Default 返回默认配置。
func Default() Config {
	base := filepath.Join(".", "data")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		base = filepath.Join(home, ".apihub")
	}
	return Config{
		Addr:     "127.0.0.1:3111",
		DBPath:   filepath.Join(base, "hub.db"),
		KeyFile:  filepath.Join(base, "hub.key"),
		AdminTok: "",
		LogLevel: "info",
	}
}

// Load 解析命令行与配置文件；优先级：命令行 > 配置文件 > 默认值。
func Load() (Config, error) {
	cfg := Default()

	var cfgPath string
	flag.StringVar(&cfgPath, "config", "", "配置文件路径（JSON）")
	flag.StringVar(&cfg.Addr, "addr", cfg.Addr, "监听地址")
	flag.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite 数据库路径")
	flag.StringVar(&cfg.KeyFile, "key", cfg.KeyFile, "AES 密钥文件")
	flag.StringVar(&cfg.AdminTok, "admin-token", "", "管理令牌（留空则从环境变量 APAPI_ADMIN_TOKEN 读取，或读/生成数据目录下的 hub.tok）")
	flag.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "日志级别 debug|info|warn")
	flag.Parse()

	// 配置文件先加载，再让显式命令行覆盖
	if cfgPath != "" {
		b, err := os.ReadFile(cfgPath)
		if err != nil {
			return cfg, fmt.Errorf("读配置文件失败: %w", err)
		}
		var fileCfg Config
		if err := json.Unmarshal(b, &fileCfg); err != nil {
			return cfg, fmt.Errorf("配置文件不是合法 JSON: %w", err)
		}
		// 仅填充命令行未显式给出的字段
		explicit := map[string]bool{}
		flag.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
		if !explicit["addr"] && fileCfg.Addr != "" {
			cfg.Addr = fileCfg.Addr
		}
		if !explicit["db"] && fileCfg.DBPath != "" {
			cfg.DBPath = fileCfg.DBPath
		}
		if !explicit["key"] && fileCfg.KeyFile != "" {
			cfg.KeyFile = fileCfg.KeyFile
		}
		if !explicit["admin-token"] && fileCfg.AdminTok != "" {
			cfg.AdminTok = fileCfg.AdminTok
		}
		if !explicit["log-level"] && fileCfg.LogLevel != "" {
			cfg.LogLevel = fileCfg.LogLevel
		}
	}

	if cfg.AdminTok == "" {
		cfg.AdminTok = os.Getenv("APAPI_ADMIN_TOKEN")
	}
	return cfg, nil
}
