FROM golang:1.27-alpine AS builder

ARG GOPROXY=https://proxy.golang.org,direct
ARG GOSUMDB=sum.golang.org
ENV GOPROXY=${GOPROXY} GOSUMDB=${GOSUMDB}

WORKDIR /app

RUN apk add --no-cache git ca-certificates tzdata

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-s -w -X github.com/oekit/core/version.Version=${VERSION} -X github.com/oekit/core/version.BuildCommit=${COMMIT}" \
    -o bin/server ./cmd/server

FROM alpine:latest

WORKDIR /app

RUN apk --no-cache add ca-certificates tzdata

COPY --from=builder /app/bin/server .
COPY --from=builder /app/etc ./etc

# 环境变量优先（oekit/core/config）；默认读 etc/config.yaml / etc/config-{env}.yaml，CONFIG_PATH 可选指向 YAML
ENV SERVER_HOST=0.0.0.0 \
    SERVER_PORT=18080 \
    LOG_LEVEL=info \
    APP_NAME=manage-service

EXPOSE 18080

CMD ["./server"]
