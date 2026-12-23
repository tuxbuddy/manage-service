.PHONY: gen-manage-rpc test-sdk build build-linux-arm64 build-linux-amd64 verify-version run dev test test-race test-cover clean docker-build docker-run lint gen-http-new gen-http-update gen-openapi gen-http-update-all gen-http-init gen-rpc gen-rpc-all kitex-install hz-install tools-install tidy fmt vet oekit-get oagentkit-get check-oekit-drift version-check changelog changelog-check migrate e2e e2e-real loadtest perf1000

APP_NAME=manage-service
MODULE_NAME=github.com/tuxbuddy/manage-service
MAIN_PATH=./cmd/server
IDL_PATH=idl
GEN_SCRIPT=./scripts/gen.sh

# ===== 构建期版本信息 =====
# 默认从 git 推导，任何 make 构建都自带 commit，不再依赖发布脚本额外传参。
# /version 读取的是 oekit/core 的 version 包变量，只能靠 -X 注入；漏注入时二进制自报 dev，
# 线上就无法分辨跑的是哪个提交（曾经就是这样）。
VERSION ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
BUILD_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
BUILD_TIME ?= $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')
VERSION_PKG := github.com/oekit/core/version
BUILD_LDFLAGS := -s -w \
  -X $(VERSION_PKG).Version=$(VERSION) \
  -X $(VERSION_PKG).BuildCommit=$(BUILD_COMMIT) \
  -X $(VERSION_PKG).BuildTime=$(BUILD_TIME)
OUT ?= bin/$(APP_NAME)

# ===== 构建与运行 =====

build:
	go build -trimpath -ldflags "$(BUILD_LDFLAGS)" -o $(OUT) $(MAIN_PATH)

# 交叉编译（发布用）：OUT 可覆盖，发布脚本据此直接产出 service-dist/server。
build-linux-arm64:
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "$(BUILD_LDFLAGS)" -o $(OUT) $(MAIN_PATH)

build-linux-amd64:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "$(BUILD_LDFLAGS)" -o $(OUT) $(MAIN_PATH)

# 断言产物里真的有 commit：发版前 / CI 可直接跑，防止版本注入被悄悄丢掉。
verify-version:
	@grep -aq "$(BUILD_COMMIT)" $(OUT) || { echo "✗ $(OUT) 未注入 commit $(BUILD_COMMIT)"; exit 1; }
	@echo "✓ $(OUT) version=$(VERSION) commit=$(BUILD_COMMIT) built=$(BUILD_TIME)"

run:
	go run -ldflags "$(BUILD_LDFLAGS)" $(MAIN_PATH)

dev:
	go run -ldflags "$(BUILD_LDFLAGS)" $(MAIN_PATH)

test:
	go test ./... -count=1

test-race:
	go test -race ./... -count=1

test-cover:
	go test ./... -coverprofile=coverage.out -count=1
	go tool cover -func=coverage.out | tail -1

clean:
	rm -rf bin/
	rm -rf logs/
	rm -rf data/

lint:
	golangci-lint run ./...

vet:
	go vet ./...

tidy:
	go mod tidy

# oekit/oagentkit 钉版矩阵漂移检查（#27）；CI 的 deps-drift job 调同一脚本。
check-oekit-drift:
	bash scripts/check-oekit-drift.sh

# ===== 迁移（#26） =====

# 显式执行一次迁移（schema 阶段 + 数据修复阶段，带跨副本锁）。
# 生产默认 SERVER_MODE=release ⇒ 启动期不迁移（MIGRATION_MODE=skip），
# 由运维在变更窗口单独执行本 target；启动期只读校验 schema。
migrate:
	go run ./cmd/migrate

# ===== 发布（#25，流程见 docs/RELEASE.md） =====

# 版本一致性门禁：VERSION ↔ CHANGELOG ↔ tag（EXPECT_VERSION=vX.Y.Z 时含 tag）
version-check:
	bash scripts/check-version-consistency.sh

# 生成/更新 CHANGELOG.md（发版预备第一步：--new vX.Y.Z）
changelog:
	bash scripts/gen-changelog.sh $(ARGS)

# CHANGELOG 与 git 历史同步门禁（发布工作流调用）
changelog-check:
	bash scripts/gen-changelog.sh --check

fmt:
	gofmt -w $$(find . -name '*.go' -not -path './.git/*')

# ===== 端到端与压测 =====

# 浏览器 E2E 在前端仓库执行（会拉起本服务与 Vite）：
#   cd ../manage-frontend && npm run test:e2e
e2e:
	cd ../manage-frontend && npm run test:e2e


e2e-real:
	bash scripts/e2e/run-real.sh

loadtest:
	bash scripts/e2e/loadtest.sh $(ARGS)
# 1000 节点规模压测（报告见 docs/PERF_1000.md）；参数：make perf1000 ARGS="-json-out /tmp/p.json"
perf1000:
	bash scripts/e2e/perf1000.sh $(ARGS)

# ===== Docker =====

docker-build:
	docker build -t $(APP_NAME):latest .

docker-run:
	docker run -p 18080:18080 $(APP_NAME):latest

# ===== Hz HTTP 代码生成 (生成到 gen/http/) =====

gen-http-new:
	@if [ -z "$(IDL)" ]; then \
		echo "用法: make gen-http-new IDL=<proto文件名>"; \
		exit 1; \
	fi
	@chmod +x $(GEN_SCRIPT)
	$(GEN_SCRIPT) hz-new $(IDL_PATH)/$(IDL)

gen-http-update:
	@if [ -z "$(IDL)" ]; then \
		echo "用法: make gen-http-update IDL=<proto文件名>"; \
		exit 1; \
	fi
	@chmod +x $(GEN_SCRIPT)
	$(GEN_SCRIPT) hz-update $(IDL_PATH)/$(IDL)

gen-http-update-all:
	@chmod +x $(GEN_SCRIPT)
	$(GEN_SCRIPT) hz-update-all

gen-http-init:
	@if [ -z "$(IDL)" ]; then \
		echo "用法: make gen-http-init IDL=<proto文件名>"; \
		exit 1; \
	fi
	@chmod +x $(GEN_SCRIPT)
	$(GEN_SCRIPT) hz-init $(IDL_PATH)/$(IDL)

# ===== OpenAPI 对外契约生成 (docs/openapi.json, issue #16) =====
# 与 docs/routes.json 同源：先刷新路由清单，再生成契约；
# CI 用 go test ./internal/transport/http/openapi 比对判红（-update 重新入库）。
gen-openapi:
	go test ./internal/transport/http/routeinv -run TestRoutesInventory -update
	go test ./internal/transport/http/openapi -run TestOpenAPISpec -update

# 对内服务和独立 SDK 共用同一份 Thrift 契约，使用 Kitex v0.16.3。
gen-manage-rpc:
	kitex -module github.com/tuxbuddy/manage-service idl/manage_rpc.thrift
	cd sdk && kitex -module github.com/tuxbuddy/manage-service/sdk -gen-path rpc/internal ../idl/manage_rpc.thrift

test-sdk:
	bash scripts/ci/check-sdk.sh

# ===== 旧版 proto RPC 代码生成 =====

gen-rpc:
	@if [ -z "$(IDL)" ]; then \
		echo "用法: make gen-rpc IDL=<proto文件路径>"; \
		exit 1; \
	fi
	@chmod +x $(GEN_SCRIPT)
	$(GEN_SCRIPT) kitex $(IDL_PATH)/$(IDL)

gen-rpc-all:
	@chmod +x $(GEN_SCRIPT)
	@for f in $$(find $(IDL_PATH)/rpc -name "*.proto" ! -name "base.proto" 2>/dev/null); do \
		if [ -f "$$f" ]; then \
			echo "生成 RPC: $$f ..."; \
			$(GEN_SCRIPT) kitex "$$f"; \
		fi \
	done

# ===== 工具安装 =====

hz-install:
	go install github.com/cloudwego/hertz/cmd/hz@latest

kitex-install:
	go install github.com/cloudwego/kitex/tool/cmd/kitex@latest

tools-install: hz-install kitex-install
	@echo "工具安装完成"

# ===== oekit / oagentkit 依赖 =====

# 按需拉齐 oekit 矩阵（单模块 @latest；或 BOM: go get github.com/oekit/oekit@latest）
oekit-get:
	go get github.com/oekit/bootstrap@latest \
		github.com/oekit/hertz@latest \
		github.com/oekit/middleware@latest \
		github.com/oekit/logx@latest \
		github.com/oekit/core@latest \
		github.com/oekit/pkg@latest \
		github.com/oekit/concurrency@latest \
		github.com/oekit/metrics@latest \
		github.com/oekit/tracing@latest \
		github.com/oekit/gormx@latest \
		github.com/oekit/redisx@latest
	go mod tidy

# oagentkit 按能力叠加（禁止 require 已退役的 agentkit 门面）
# 示例：make oagentkit-get MODULES="github.com/oagentkit/llm github.com/oagentkit/rag"
oagentkit-get:
	@if [ -z "$(MODULES)" ]; then \
		echo '用法: make oagentkit-get MODULES="github.com/oagentkit/llm github.com/oagentkit/rag"'; \
		echo '能力对照见 docs/OEKIT_OAGENTKIT.md'; \
		exit 1; \
	fi
	go get $(MODULES)
	go mod tidy

# ===== 兼容旧命令 =====

gen-new: gen-http-new
gen-update: gen-http-update
gen-update-all: gen-http-update-all

all: tidy build
