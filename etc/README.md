# etc/ - 配置文件目录

此目录存放配置文件（YAML），**仅存放配置文件，不含 Go 代码**。

## 文件说明

- `config.yaml` - 主配置文件（容器镜像内默认读取）
- `config-{env}.yaml` - 按环境配置（本地开发默认读取 `config-local.yaml`）
- `config.yaml.example` - 配置示例模板
- `nacos-config.yaml.example` - Nacos 远程配置 dataId 模板

## 加载方式

- 默认（未设置 `CONFIG_PATH`）：由 oekit `config.LoadBootstrap` 按 `CONFIG_ENV`
  （缺省 `local`）读取，查找顺序为 `etc/config.yaml` 优先，其次
  `etc/config-{env}.yaml`；候选文件均不存在时视为可选，继续纯环境变量启动。
- 显式 `CONFIG_PATH`：由 oekit `config.LoadFile` 读取指定路径（`Init(path)` 等价）。
- 优先级：环境变量 > YAML > 代码默认值。

## 配置示例

```yaml
server:
  host: "0.0.0.0"
  port: 8080

database:
  driver: mysql
  host: localhost
  port: 3306
  user: root
  password: ""
  db_name: mydb

redis:
  host: localhost
  port: 6379
  password: ""
  db: 0

log:
  level: info
  filename: ""
  max_size: 100
  max_backups: 3
  max_age: 7
  compress: true

app:
  name: "My App"
  version: "1.0.0"
```

## 环境配置

建议通过环境变量覆盖敏感配置：

```bash
export CONFIG_ENV=local          # 选择 etc/config-local.yaml（缺省 local）
export DB_PASSWORD=secret
export REDIS_PASSWORD=secret
```

也可以显式指定路径：

```bash
export CONFIG_PATH=etc/config-local.yaml
```

## 多环境配置

```
etc/
├── config.yaml         # 容器镜像内默认配置（优先于 config-{env}.yaml）
├── config-local.yaml   # 本地开发配置（CONFIG_ENV=local，缺省）
├── config-prod.yaml    # 生产配置（CONFIG_ENV=prod）
└── config-test.yaml    # 测试配置（CONFIG_ENV=test）
```

## 注意

- Go 配置代码放在 `internal/conf/`
- 不要将敏感信息（真实密码）提交到版本控制
