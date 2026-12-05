// Package conf 加载服务配置：env 优先（oekit/core/config），支持 CONFIG_PATH YAML 叠加。
package conf

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/oekit/core/config"
)

type Config struct {
	Server          ServerConfig
	Database        DatabaseConfig
	Redis           *RedisConfig
	Log             LogConfig
	App             AppConfig
	Agent           AgentConfig
	Auth            AuthConfig
	ShutdownTimeout time.Duration
	// CORSAllowOrigins 生产建议显式白名单；空 = ["*"]（仅开发）。
	CORSAllowOrigins []string
	// Tracing OTLP 导出；Endpoint 空 = 只装本地 provider。
	Tracing TracingConfig
}

type ServerConfig struct {
	Host         string
	Port         int
	Mode         string
	ReadTimeout  int
	WriteTimeout int
}

type DatabaseConfig struct {
	Driver   string
	Host     string
	Port     int
	User     string
	Password string
	DBName   string
	SSLMode  string
}

func (c *DatabaseConfig) DSN() string {
	switch c.Driver {
	case "mysql":
		return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=True&loc=Local",
			c.User, c.Password, c.Host, c.Port, c.DBName)
	case "postgres":
		return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
			c.Host, c.Port, c.User, c.Password, c.DBName, c.SSLMode)
	case "sqlite":
		return c.DBName
	default:
		return ""
	}
}

type RedisConfig struct {
	Host     string
	Port     int
	Password string
	DB       int
}

func (c *RedisConfig) Addr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

type LogConfig struct {
	Level      string
	Filename   string
	MaxSize    int
	MaxBackups int
	MaxAge     int
	Compress   bool
}

type AppConfig struct {
	Name    string
	Version string
}

// AgentConfig 控制受管节点（agent）的在线判定与接入鉴权。
type AgentConfig struct {
	// OfflineThresholdSec 超过该秒数没有心跳即视为离线；缺省 180。
	OfflineThresholdSec int
	// RegisterToken 非空时，agent 注册与心跳必须携带 X-Agent-Token；为空则放行并告警。
	RegisterToken string
}

// AuthConfig 控制台登录与令牌。
type AuthConfig struct {
	// JWTSecret 签名密钥；为空时使用开发密钥并在启动时告警。
	JWTSecret string
	// TokenTTLHours 令牌有效期（小时）；缺省 24。
	TokenTTLHours int
	// AdminInitialPassword 首次启动创建 admin 时的密码；为空时用 admin123 并告警。
	AdminInitialPassword string
}

type TracingConfig struct {
	Endpoint   string  // 如 tempo.zeus.svc:4317（grpc）或 http://tempo:4318（http）
	Protocol   string  // grpc（缺省）| http
	Insecure   bool    // 集群内无证书通常 true
	SampleRate float64 // 0~1；>=1 或 0 均为全量
}

// Load 读取并校验配置；env 覆盖 YAML（12-factor）。
// CONFIG_PATH 指向的 YAML 作为本地开发底，环境变量始终优先（core/config ApplyEnvOverlay 口径）。
// GlobalConfig 供 CLI/测试/框架读取（Init 后有效）。
var GlobalConfig *Config

// Init 兼容入口：可选 config 路径，成功后写入 GlobalConfig。
// InitWithDefault 兼容旧调用：仅加载默认配置。
func InitWithDefault() error {
	return Init()
}

func Init(configPaths ...string) error {
	if len(configPaths) > 0 && configPaths[0] != "" {
		_ = os.Setenv("CONFIG_PATH", configPaths[0])
	}
	cfg, err := Load()
	if err != nil {
		return err
	}
	GlobalConfig = cfg
	return nil
}

// expandEnvPlaceholders 仅展开 ${VAR} 形态；未设置变量与 $VAR/$$ 等 shell 特殊写法保持字面量。
func expandEnvPlaceholders(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '$' && i+2 < len(s) && s[i+1] == '{' {
			rel := s[i+2:]
			if j := strings.IndexByte(rel, '}'); j >= 0 {
				key := rel[:j]
				if key != "" {
					if v, ok := os.LookupEnv(key); ok {
						b.WriteString(v)
					} else {
						b.WriteString(s[i : i+3+j])
					}
					i += 3 + j
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func loadYAMLExpanded(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return config.Unmarshal([]byte(expandEnvPlaceholders(string(data))), dst)
}

func Load() (*Config, error) {
	// 本地 YAML 底（可选）：存在才读，失败不阻断（纯 env 部署）
	if path := config.Get("CONFIG_PATH"); path != "" {
		if _, err := os.Stat(path); err == nil {
			var fileCfg fileConfig
			if err := loadYAMLExpanded(path, &fileCfg); err != nil {
				return nil, fmt.Errorf("load config file %s: %w", path, err)
			}
			applyFileDefaults(&fileCfg)
		}
	} else if _, err := os.Stat("configs/config.yaml"); err == nil {
		var fileCfg fileConfig
		if err := loadYAMLExpanded("configs/config.yaml", &fileCfg); err == nil {
			applyFileDefaults(&fileCfg)
		}
	}

	enabledRedis := false
	if v, ok := config.GetBool("ENABLE_REDIS"); ok {
		enabledRedis = v
	}

	cfg := &Config{
		Server: ServerConfig{
			Host:         config.GetStringWithDefault("SERVER_HOST", fileDefaults.serverHost),
			Port:         config.GetIntWithDefault("SERVER_PORT", fileDefaults.serverPort),
			Mode:         config.GetStringWithDefault("SERVER_MODE", "debug"),
			ReadTimeout:  config.GetIntWithDefault("SERVER_READ_TIMEOUT", 30),
			WriteTimeout: config.GetIntWithDefault("SERVER_WRITE_TIMEOUT", 30),
		},
		Database: DatabaseConfig{
			Driver:   config.GetStringWithDefault("DB_DRIVER", fileDefaults.dbDriver),
			Host:     config.GetStringWithDefault("DB_HOST", fileDefaults.dbHost),
			Port:     config.GetIntWithDefault("DB_PORT", fileDefaults.dbPort),
			User:     config.GetStringWithDefault("DB_USER", fileDefaults.dbUser),
			Password: config.GetStringWithDefault("DB_PASSWORD", fileDefaults.dbPassword),
			DBName:   config.GetStringWithDefault("DB_NAME", fileDefaults.dbName),
			SSLMode:  config.GetStringWithDefault("DB_SSL_MODE", "disable"),
		},
		Log: LogConfig{
			Level:      config.GetStringWithDefault("LOG_LEVEL", fileDefaults.logLevel),
			Filename:   config.Get("LOG_FILENAME"),
			MaxSize:    config.GetIntWithDefault("LOG_MAX_SIZE", 100),
			MaxBackups: config.GetIntWithDefault("LOG_MAX_BACKUPS", 10),
			MaxAge:     config.GetIntWithDefault("LOG_MAX_AGE", 30),
			Compress:   true,
		},
		App: AppConfig{
			Name:    config.GetStringWithDefault("APP_NAME", fileDefaults.appName),
			Version: config.GetStringWithDefault("APP_VERSION", "1.0.0"),
		},
		Agent: AgentConfig{
			OfflineThresholdSec: config.GetIntWithDefault("AGENT_OFFLINE_THRESHOLD_SEC", fileDefaults.agentOfflineThresholdSec),
			RegisterToken:       config.GetStringWithDefault("AGENT_REGISTER_TOKEN", fileDefaults.agentRegisterToken),
		},
		Auth: AuthConfig{
			JWTSecret:            config.GetStringWithDefault("AUTH_JWT_SECRET", fileDefaults.authJWTSecret),
			TokenTTLHours:        config.GetIntWithDefault("AUTH_TOKEN_TTL_HOURS", fileDefaults.authTokenTTLHours),
			AdminInitialPassword: config.GetStringWithDefault("ADMIN_INITIAL_PASSWORD", fileDefaults.authAdminInitialPassword),
		},
		ShutdownTimeout:  config.ParseDuration(config.Get("SHUTDOWN_TIMEOUT"), 10*time.Second),
		CORSAllowOrigins: splitCSV(config.Get("CORS_ALLOW_ORIGINS")),
		Tracing: TracingConfig{
			Endpoint:   config.Get("TRACING_ENDPOINT"),
			Protocol:   config.GetStringWithDefault("TRACING_PROTOCOL", "grpc"),
			Insecure:   parseBoolDefault("TRACING_INSECURE", true),
			SampleRate: parseFloatDefault("TRACING_SAMPLE_RATE", 1.0),
		},
	}

	redisAddr := config.Get("REDIS_ADDR")
	if enabledRedis || redisAddr != "" || fileDefaults.redisEnabled {
		host, port := "127.0.0.1", 6379
		if redisAddr != "" {
			host, port = splitHostPort(redisAddr, host, port)
		} else {
			host = config.GetStringWithDefault("REDIS_HOST", fileDefaults.redisHost)
			port = config.GetIntWithDefault("REDIS_PORT", fileDefaults.redisPort)
		}
		cfg.Redis = &RedisConfig{
			Host:     host,
			Port:     port,
			Password: config.GetStringWithDefault("REDIS_PASSWORD", fileDefaults.redisPassword),
			DB:       config.GetIntWithDefault("REDIS_DB", 0),
		}
	}

	// 文档别名：DATABASE_PASSWORD / DATABASE_SSL_MODE
	if v := os.Getenv("DATABASE_PASSWORD"); v != "" {
		cfg.Database.Password = v
	}
	if v := os.Getenv("DATABASE_SSL_MODE"); v != "" {
		cfg.Database.SSLMode = v
	} else if v := os.Getenv("SSL_MODE"); v != "" {
		cfg.Database.SSLMode = v
	}
	if cfg.Database.Driver == "" {
		return nil, fmt.Errorf("config: DB_DRIVER 必填")
	}
	switch cfg.Database.Driver {
	case "sqlite", "mysql", "postgres":
	default:
		return nil, fmt.Errorf("config: unsupported DB_DRIVER %q", cfg.Database.Driver)
	}
	if cfg.Database.Driver != "sqlite" && cfg.Database.DBName == "" {
		return nil, fmt.Errorf("config: DB_NAME 必填（非 sqlite）")
	}
	if cfg.App.Name == "" {
		return nil, fmt.Errorf("config: APP_NAME 必填")
	}
	return cfg, nil
}

// fileConfig 是 configs/config.yaml 的结构（仅作 env 缺省底）。
type fileConfig struct {
	Server struct {
		Host string `yaml:"host"`
		Port int    `yaml:"port"`
	} `yaml:"server"`
	Database struct {
		Driver   string `yaml:"driver"`
		Host     string `yaml:"host"`
		Port     int    `yaml:"port"`
		User     string `yaml:"user"`
		Password string `yaml:"password"`
		DBName   string `yaml:"db_name"`
	} `yaml:"database"`
	Redis *struct {
		Host     string `yaml:"host"`
		Port     int    `yaml:"port"`
		Password string `yaml:"password"`
	} `yaml:"redis"`
	Log struct {
		Level string `yaml:"level"`
	} `yaml:"log"`
	App struct {
		Name    string `yaml:"name"`
		Version string `yaml:"version"`
	} `yaml:"app"`
	Agent struct {
		OfflineThresholdSec int    `yaml:"offline_threshold_sec"`
		RegisterToken       string `yaml:"register_token"`
	} `yaml:"agent"`
	Auth struct {
		JWTSecret            string `yaml:"jwt_secret"`
		TokenTTLHours        int    `yaml:"token_ttl_hours"`
		AdminInitialPassword string `yaml:"admin_initial_password"`
	} `yaml:"auth"`
}

var fileDefaults struct {
	serverHost    string
	serverPort    int
	dbDriver      string
	dbHost        string
	dbPort        int
	dbUser        string
	dbPassword    string
	dbName        string
	logLevel      string
	appName       string
	redisEnabled  bool
	redisHost     string
	redisPort     int
	redisPassword string
	// agentOfflineThresholdSec 缺省 180 秒。
	agentOfflineThresholdSec int
	agentRegisterToken       string
	authJWTSecret            string
	authTokenTTLHours        int
	authAdminInitialPassword string
}

func applyFileDefaults(f *fileConfig) {
	if f.Server.Host != "" {
		fileDefaults.serverHost = f.Server.Host
	}
	if f.Server.Port != 0 {
		fileDefaults.serverPort = f.Server.Port
	} else {
		fileDefaults.serverPort = 18080
	}
	if f.Database.Driver != "" {
		fileDefaults.dbDriver = f.Database.Driver
	} else {
		fileDefaults.dbDriver = "sqlite"
	}
	fileDefaults.dbHost = f.Database.Host
	fileDefaults.dbPort = f.Database.Port
	fileDefaults.dbUser = f.Database.User
	fileDefaults.dbPassword = f.Database.Password
	if f.Database.DBName != "" {
		fileDefaults.dbName = f.Database.DBName
	} else {
		fileDefaults.dbName = "./data/app.db"
	}
	if f.Log.Level != "" {
		fileDefaults.logLevel = f.Log.Level
	} else {
		fileDefaults.logLevel = "info"
	}
	if f.App.Name != "" {
		fileDefaults.appName = f.App.Name
	} else {
		fileDefaults.appName = "manage-service"
	}
	if f.Agent.OfflineThresholdSec > 0 {
		fileDefaults.agentOfflineThresholdSec = f.Agent.OfflineThresholdSec
	} else if fileDefaults.agentOfflineThresholdSec <= 0 {
		fileDefaults.agentOfflineThresholdSec = 180
	}
	fileDefaults.agentRegisterToken = f.Agent.RegisterToken
	fileDefaults.authJWTSecret = f.Auth.JWTSecret
	fileDefaults.authAdminInitialPassword = f.Auth.AdminInitialPassword
	if f.Auth.TokenTTLHours > 0 {
		fileDefaults.authTokenTTLHours = f.Auth.TokenTTLHours
	} else if fileDefaults.authTokenTTLHours <= 0 {
		fileDefaults.authTokenTTLHours = 24
	}
	if f.Redis != nil {
		fileDefaults.redisEnabled = true
		fileDefaults.redisHost = f.Redis.Host
		fileDefaults.redisPort = f.Redis.Port
		fileDefaults.redisPassword = f.Redis.Password
	}
}

func init() {
	// 无 YAML 时的硬默认
	fileDefaults.serverPort = 18080
	fileDefaults.dbDriver = "sqlite"
	fileDefaults.dbName = "./data/app.db"
	fileDefaults.logLevel = "info"
	fileDefaults.appName = "manage-service"
	fileDefaults.redisHost = "127.0.0.1"
	fileDefaults.redisPort = 6379
}

func splitHostPort(addr, defHost string, defPort int) (string, int) {
	host, port := defHost, defPort
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			host = addr[:i]
			fmt.Sscanf(addr[i+1:], "%d", &port)
			break
		}
	}
	return host, port
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			part := s[start:i]
			if part != "" {
				out = append(out, part)
			}
			start = i + 1
		}
	}
	return out
}

func parseBoolDefault(key string, def bool) bool {
	if v, ok := config.GetBool(key); ok {
		return v
	}
	return def
}

func parseFloatDefault(key string, def float64) float64 {
	s := config.Get(key)
	if s == "" {
		return def
	}
	var f float64
	if _, err := fmt.Sscanf(s, "%f", &f); err != nil {
		return def
	}
	return f
}
