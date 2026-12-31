package conf

import "testing"

// Validate 是 Load 末尾与 Nacos 首读合并快照同口径的校验：结构必需项 +
// 生产模式必需项。
func TestValidateStructuralChecks(t *testing.T) {
	base := &Config{
		App:      AppConfig{Name: "manage-service"},
		Database: DatabaseConfig{Driver: "sqlite"},
	}
	if err := Validate(base); err != nil {
		t.Fatalf("最小合法配置不应报错: %v", err)
	}

	noApp := *base
	noApp.App.Name = ""
	if err := Validate(&noApp); err == nil {
		t.Error("APP_NAME 为空应报错")
	}

	noDriver := *base
	noDriver.Database.Driver = ""
	if err := Validate(&noDriver); err == nil {
		t.Error("DB_DRIVER 为空应报错")
	}

	badDriver := *base
	badDriver.Database.Driver = "oracle"
	if err := Validate(&badDriver); err == nil {
		t.Error("未支持的 DB_DRIVER 应报错")
	}

	my := *base
	my.Database.Driver = "mysql"
	my.Database.DBName = "manage"
	if err := Validate(&my); err == nil {
		t.Error("mysql 缺 max_open_conns 应报错")
	}
	my.Database.MaxOpenConns = DefaultSQLMaxOpenConns
	if err := Validate(&my); err != nil {
		t.Fatalf("mysql 配置齐全不应报错: %v", err)
	}
	my.Database.DBName = ""
	if err := Validate(&my); err == nil {
		t.Error("mysql 缺 DB_NAME 应报错")
	}

	if Validate(nil) != nil {
		t.Error("nil 应安全返回 nil")
	}
}
