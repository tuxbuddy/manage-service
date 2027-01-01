# idl/http/ - HTTP API 定义

此目录存放 Hz HTTP API 的服务 IDL 定义文件（agent.proto、common.proto 等）。
统一运维接口 `/healthz`、`/readyz`、`/version`、`/status` 由 `internal/transport/http/ops`
直接注册，不再通过 HTTP IDL 定义。

## 代码生成

```bash
# 生成 HTTP 代码（以具体 IDL 文件为准）
make gen-http-update IDL=http/agent.proto
```

## 添加新服务

1. 在此目录创建新的 `.proto` 文件
2. 引入 `api/api.proto` 使用 HTTP 注解
3. 定义请求/响应消息和服务接口
4. 执行代码生成命令

```protobuf
syntax = "proto3";
package http.example;
option go_package = "github.com/tuxbuddy/manage-service/gen/http/model/example";

import "api/api.proto";

message ExampleReq {
    string name = 1 [(api.query) = "name"];
}

message ExampleResp {
    string message = 1 [(api.body) = "message"];
}

service ExampleService {
    rpc Hello(ExampleReq) returns (ExampleResp) {
        option (api.get) = "/api/v1/hello";
    }
}
```
