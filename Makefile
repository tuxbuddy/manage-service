.PHONY: build run test clean docker-build docker-run lint gen-http-new gen-http-update gen-http-update-all gen-http-init gen-rpc gen-rpc-all kitex-install hz-install tools-install tidy fmt vet oekit-get oagentkit-get

APP_NAME=manage-service
MODULE_NAME=github.com/yi-nology/manage-service
MAIN_PATH=./cmd/server
IDL_PATH=idl
GEN_SCRIPT=./scripts/gen.sh

# ===== 构建与运行 =====

build:
	go build -o bin/$(APP_NAME) $(MAIN_PATH)

run:
	go run $(MAIN_PATH)/main.go

dev:
	go run $(MAIN_PATH)/main.go

test:
	go test ./... -count=1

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

fmt:
	gofmt -w $$(find . -name '*.go' -not -path './.git/*')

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

# ===== Kitex RPC 代码生成 (生成到 gen/rpc/) =====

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
