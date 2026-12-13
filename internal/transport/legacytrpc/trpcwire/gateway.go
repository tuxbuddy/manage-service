// Package trpcwire 提供旧 tRPC 二进制帧（unary，protobuf/json 序列化）兼容入口。
//
// 它只实现协议编解码，不引入旧 footstone/sysdiagnose/msg-etl/trpc-go 运行时：
// 每个请求解码后转发到同进程的 legacytrpc JSON 适配器，再把 JSON 响应编码回 protobuf。
package trpcwire

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oekit/concurrency/async"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	trpcpb "trpc.group/trpc/trpc-protocol/pb/go/trpc"

	"github.com/tuxbuddy/manage-service/internal/transport/legacymetrics"
)

//go:embed descriptors.pb
var descriptorBytes []byte

const (
	frameHeadLen   = 16
	magicValue     = 0x930
	maxFrameSize   = 64 << 20
	unaryFrame     = uint8(trpcpb.TrpcDataFrameType_TRPC_UNARY_FRAME)
	onewayCallType = uint32(trpcpb.TrpcCallType_TRPC_ONEWAY_CALL)
)

// Gateway 把旧 tRPC unary 帧翻译成内部 legacytrpc JSON HTTP 调用。
type Gateway struct {
	files        *protoregistry.Files
	services     map[string]protoreflect.ServiceDescriptor
	baseURL      string
	defaultToken string
	client       *http.Client
	tlsCertFile  string
	tlsKeyFile   string
	clientCAFile string
	requireCert  bool
}

// Config 是二进制 tRPC 兼容入口的配置。
type Config struct {
	// BaseURL 指向同进程 HTTP 端口，例如 http://127.0.0.1:18080。
	BaseURL string
	// DefaultToken 用于旧客户端不携带鉴权 metadata 的场景；空则不注入。
	DefaultToken string
	// Timeout 是单次内部 HTTP 调用超时；缺省 60s。
	Timeout time.Duration
	// TLSCertFile/TLSKeyFile 非空时启用 TLS。
	TLSCertFile string
	TLSKeyFile  string
	// ClientCAFile 非空时校验客户端证书；RequireClientCert=true 时强制 mTLS。
	ClientCAFile      string
	RequireClientCert bool
}

// New 解析内嵌的旧 proto 描述符并构造网关。
func New(cfg Config) (*Gateway, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("trpc gateway: base URL is required")
	}
	files, services, err := loadDescriptors()
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &Gateway{
		files: files, services: services, baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		defaultToken: strings.TrimSpace(cfg.DefaultToken),
		client:       &http.Client{Timeout: timeout},
		tlsCertFile:  strings.TrimSpace(cfg.TLSCertFile),
		tlsKeyFile:   strings.TrimSpace(cfg.TLSKeyFile),
		clientCAFile: strings.TrimSpace(cfg.ClientCAFile),
		requireCert:  cfg.RequireClientCert,
	}, nil
}

// ServiceCount 返回描述符中的旧服务数量（测试/诊断用）。
func (g *Gateway) ServiceCount() int { return len(g.services) }

// Run 在 addr 上提供旧 tRPC unary 服务，直到 ctx 取消。
func (g *Gateway) Run(ctx context.Context, addr string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if g.tlsCertFile != "" || g.tlsKeyFile != "" {
		tlsConfig, err := g.buildTLSConfig()
		if err != nil {
			_ = listener.Close()
			return err
		}
		listener = tls.NewListener(listener, tlsConfig)
	}
	defer listener.Close()
	var closed sync.Once
	closeListener := func() { closed.Do(func() { _ = listener.Close() }) }
	async.GoSafeLabeled("trpcwire-close-watch", func() {
		<-ctx.Done()
		closeListener()
	})
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		async.GoSafeLabeled("trpcwire-conn", func() { g.serveConn(ctx, conn) })
	}
}

func (g *Gateway) serveConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	reader := io.Reader(conn)
	for {
		frame, err := readFrame(reader)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				// 协议错误：关闭连接前尽量回一个 decode error。
				_ = err
			}
			return
		}
		rsp, oneway, err := g.handleFrame(ctx, frame)
		if err != nil {
			return
		}
		if oneway {
			continue
		}
		if _, err := conn.Write(rsp); err != nil {
			return
		}
	}
}

func readFrame(reader io.Reader) ([]byte, error) {
	head := make([]byte, frameHeadLen)
	if _, err := io.ReadFull(reader, head); err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint16(head[:2]) != magicValue {
		return nil, errors.New("trpc frame: bad magic")
	}
	total := binary.BigEndian.Uint32(head[4:8])
	if total < frameHeadLen || total > maxFrameSize {
		return nil, fmt.Errorf("trpc frame: invalid total length %d", total)
	}
	frame := make([]byte, total)
	copy(frame, head)
	if _, err := io.ReadFull(reader, frame[frameHeadLen:]); err != nil {
		return nil, err
	}
	return frame, nil
}

type frameHead struct {
	frameType       uint8
	streamFrameType uint8
	streamID        uint32
	protocolVersion uint8
	reserved        uint8
}

func (g *Gateway) handleFrame(ctx context.Context, frame []byte) ([]byte, bool, error) {
	if len(frame) < frameHeadLen {
		return nil, false, errors.New("trpc frame: too short")
	}
	head := frameHead{
		frameType: frame[2], streamFrameType: frame[3],
		streamID:        binary.BigEndian.Uint32(frame[10:14]),
		protocolVersion: frame[14], reserved: frame[15],
	}
	if head.frameType != unaryFrame {
		return encodeErrorFrame(head, nil, trpcpb.TrpcRetCode_TRPC_SERVER_DECODE_ERR,
			"streaming frames are not supported"), false, nil
	}
	headerLen := int(binary.BigEndian.Uint16(frame[8:10]))
	if len(frame) < frameHeadLen+headerLen {
		return nil, false, errors.New("trpc frame: header length overflow")
	}
	request := &trpcpb.RequestProtocol{}
	if err := proto.Unmarshal(frame[frameHeadLen:frameHeadLen+headerLen], request); err != nil {
		return encodeErrorFrame(head, nil, trpcpb.TrpcRetCode_TRPC_SERVER_DECODE_ERR,
			"decode request header: "+err.Error()), false, nil
	}
	attachmentSize := int(request.GetAttachmentSize())
	bodyEnd := len(frame) - attachmentSize
	bodyBegin := frameHeadLen + headerLen
	if bodyEnd < bodyBegin {
		return encodeErrorFrame(head, request, trpcpb.TrpcRetCode_TRPC_SERVER_DECODE_ERR,
			"invalid attachment size"), false, nil
	}
	rawBody, err := decompressBody(int(request.GetContentEncoding()), frame[bodyBegin:bodyEnd])
	if err != nil {
		return encodeErrorFrame(head, request, trpcpb.TrpcRetCode_TRPC_SERVER_DECODE_ERR,
			err.Error()), false, nil
	}
	serviceName, methodName, err := requestTarget(request)
	if err != nil {
		return encodeErrorFrame(head, request, trpcpb.TrpcRetCode_TRPC_SERVER_NOSERVICE_ERR,
			err.Error()), false, nil
	}
	service, resolvedName, ok := g.resolveService(serviceName)
	if !ok {
		// 未知服务用固定标签计数，避免用户输入进 label 撑爆序列。
		legacymetrics.CountTRPC("unimplemented", "unimplemented", legacymetrics.TransportBinary)
		return encodeErrorFrame(head, request, trpcpb.TrpcRetCode_TRPC_SERVER_NOSERVICE_ERR,
			"legacy service not found: "+serviceName), false, nil
	}
	serviceName = resolvedName
	method := service.Methods().ByName(protoreflect.Name(methodName))
	if method == nil {
		legacymetrics.CountTRPC(serviceName, "unimplemented", legacymetrics.TransportBinary)
		return encodeErrorFrame(head, request, trpcpb.TrpcRetCode_TRPC_SERVER_NOFUNC_ERR,
			"legacy method not found: "+serviceName+"/"+methodName), false, nil
	}
	// 旧 tRPC 二进制入口调用量打点（issue #5）。此后请求会转发到 legacytrpc
	// JSON 适配层，适配层按 json_http 另计一次，transport 标签区分两个入口。
	legacymetrics.CountTRPC(serviceName, methodName, legacymetrics.TransportBinary)
	payload, frameworkRet, decodeErr := decodeRequestBody(request, method, rawBody)
	if decodeErr != "" {
		return encodeErrorFrame(head, request, frameworkRet, decodeErr), false, nil
	}
	token := legacyToken(request, g.defaultToken)
	data, funcRet, funcErr, callErr := g.invoke(ctx, serviceName, methodName, token, payload)
	if callErr != nil {
		return encodeErrorFrame(head, request, trpcpb.TrpcRetCode_TRPC_SERVER_SYSTEM_ERR,
			callErr.Error()), request.GetCallType() == onewayCallType, nil
	}
	if funcErr != "" {
		return encodeErrorFrameCode(head, request, funcRet, funcErr),
			request.GetCallType() == onewayCallType, nil
	}
	rspBody, encodeErr := encodeResponseBody(request, method, data)
	if encodeErr != "" {
		return encodeErrorFrame(head, request, trpcpb.TrpcRetCode_TRPC_SERVER_ENCODE_ERR,
			encodeErr), false, nil
	}
	return encodeSuccessFrame(head, request, rspBody), request.GetCallType() == onewayCallType, nil
}

func (g *Gateway) resolveService(name string) (protoreflect.ServiceDescriptor, string, bool) {
	if service, ok := g.services[name]; ok {
		return service, name, true
	}
	aliases := []string{
		// 品牌前缀归一：descriptors 的契约名以 ocmanager 为准，manage 前缀
		// （控制面/前端改名）入站时落到同一份描述查表。
		strings.Replace(name, "trpc.manage.", "trpc.ocmanager.", 1),
		strings.Replace(name, "trpc.ocmanager.footstone.repositorynode.",
			"trpc.ocmanager.repositorynode.", 1),
		strings.Replace(name, "trpc.ocmanager.repositorynode.",
			"trpc.ocmanager.footstone.repositorynode.", 1),
	}
	for _, alias := range aliases {
		if alias != name {
			if service, ok := g.services[alias]; ok {
				return service, name, true
			}
		}
	}
	return nil, name, false
}

func requestTarget(request *trpcpb.RequestProtocol) (string, string, error) {
	funcName := strings.Trim(string(request.GetFunc()), "/")
	serviceName := strings.Trim(string(request.GetCallee()), "/")
	if strings.Contains(funcName, "/") {
		parts := strings.Split(funcName, "/")
		if serviceName == "" {
			serviceName = strings.Join(parts[:len(parts)-1], "/")
		}
		funcName = parts[len(parts)-1]
	}
	if serviceName == "" {
		return "", "", errors.New("request does not carry callee service")
	}
	if funcName == "" {
		return "", "", errors.New("request does not carry method")
	}
	return serviceName, funcName, nil
}

func decodeRequestBody(request *trpcpb.RequestProtocol, method protoreflect.MethodDescriptor,
	body []byte,
) ([]byte, trpcpb.TrpcRetCode, string) {
	switch request.GetContentType() {
	case uint32(trpcpb.TrpcContentEncodeType_TRPC_PROTO_ENCODE):
		if len(body) == 0 {
			return []byte("{}"), 0, ""
		}
		message := dynamicpb.NewMessage(method.Input())
		if err := proto.Unmarshal(body, message); err != nil {
			return nil, trpcpb.TrpcRetCode_TRPC_SERVER_DECODE_ERR, "decode protobuf request: " + err.Error()
		}
		raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(message)
		if err != nil {
			return nil, trpcpb.TrpcRetCode_TRPC_SERVER_ENCODE_ERR, "convert request to JSON: " + err.Error()
		}
		return raw, 0, ""
	case uint32(trpcpb.TrpcContentEncodeType_TRPC_JSON_ENCODE):
		if len(bytes.TrimSpace(body)) == 0 {
			return []byte("{}"), 0, ""
		}
		message := dynamicpb.NewMessage(method.Input())
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, message); err != nil {
			return nil, trpcpb.TrpcRetCode_TRPC_SERVER_DECODE_ERR, "decode JSON request: " + err.Error()
		}
		raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(message)
		if err != nil {
			return nil, trpcpb.TrpcRetCode_TRPC_SERVER_ENCODE_ERR, "normalize JSON request: " + err.Error()
		}
		return raw, 0, ""
	default:
		return nil, trpcpb.TrpcRetCode_TRPC_SERVER_DECODE_ERR,
			fmt.Sprintf("unsupported serialization type %d", request.GetContentType())
	}
}

func (g *Gateway) invoke(ctx context.Context, serviceName, methodName, token string,
	payload []byte,
) (json.RawMessage, int, string, error) {
	url := g.baseURL + "/" + strings.TrimPrefix(serviceName, "/") + "/" + methodName
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Token", token)
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFrameSize))
	if err != nil {
		return nil, 0, "", err
	}
	var envelope struct {
		Code         int             `json:"code"`
		Message      string          `json:"message"`
		Data         json.RawMessage `json:"data"`
		Success      *bool           `json:"success"`
		ReturnCode   int             `json:"return_code"`
		ErrorMessage string          `json:"error_message"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, 0, "", fmt.Errorf("legacy adapter returned non-JSON response: %w", err)
	}
	if envelope.Success != nil && !*envelope.Success {
		message := envelope.ErrorMessage
		if message == "" {
			message = envelope.Message
		}
		return nil, envelope.ReturnCode, message, nil
	}
	if envelope.Code != 0 {
		message := envelope.Message
		if message == "" {
			message = "legacy adapter request failed"
		}
		return nil, envelope.Code, message, nil
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return json.RawMessage("{}"), 0, "", nil
	}
	return envelope.Data, 0, "", nil
}

func encodeResponseBody(request *trpcpb.RequestProtocol, method protoreflect.MethodDescriptor,
	data json.RawMessage,
) ([]byte, string) {
	if request.GetContentType() == uint32(trpcpb.TrpcContentEncodeType_TRPC_JSON_ENCODE) {
		return data, ""
	}
	message := dynamicpb.NewMessage(method.Output())
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, "decode adapter JSON: " + err.Error()
	}
	value = coerceMessage(method.Output(), value)
	normalized, err := json.Marshal(value)
	if err != nil {
		return nil, "normalize response JSON: " + err.Error()
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(normalized, message); err != nil {
		return nil, "encode protobuf response: " + err.Error()
	}
	out, err := proto.Marshal(message)
	if err != nil {
		return nil, "marshal protobuf response: " + err.Error()
	}
	return out, ""
}

func legacyToken(request *trpcpb.RequestProtocol, fallback string) string {
	if request.GetTransInfo() != nil {
		for _, key := range []string{"X-Token", "x-token", "authorization", "Authorization",
			"token", "trpc-authorization", "trpc-x-token"} {
			if value := strings.TrimSpace(string(request.GetTransInfo()[key])); value != "" {
				value = strings.TrimPrefix(value, "Bearer ")
				return strings.TrimSpace(value)
			}
		}
	}
	return fallback
}

func decompressBody(encoding int, body []byte) ([]byte, error) {
	switch trpcpb.TrpcCompressType(encoding) {
	case trpcpb.TrpcCompressType_TRPC_DEFAULT_COMPRESS:
		return body, nil
	case trpcpb.TrpcCompressType_TRPC_GZIP_COMPRESS:
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("gzip request: %w", err)
		}
		defer reader.Close()
		return io.ReadAll(reader)
	case trpcpb.TrpcCompressType_TRPC_ZLIB_COMPRESS:
		reader, err := zlib.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("zlib request: %w", err)
		}
		defer reader.Close()
		return io.ReadAll(reader)
	default:
		return nil, fmt.Errorf("unsupported compression type %d", encoding)
	}
}

func encodeSuccessFrame(head frameHead, request *trpcpb.RequestProtocol, body []byte) []byte {
	response := &trpcpb.ResponseProtocol{
		Version: request.GetVersion(), CallType: request.GetCallType(),
		RequestId: request.GetRequestId(), MessageType: request.GetMessageType(),
		ContentType: request.GetContentType(), ContentEncoding: 0,
	}
	return buildFrame(head, response, body)
}

func encodeErrorFrame(head frameHead, request *trpcpb.RequestProtocol, code trpcpb.TrpcRetCode,
	message string,
) []byte {
	response := &trpcpb.ResponseProtocol{Ret: int32(code), ErrorMsg: []byte(message)}
	if request != nil {
		response.Version = request.GetVersion()
		response.CallType = request.GetCallType()
		response.RequestId = request.GetRequestId()
		response.MessageType = request.GetMessageType()
		response.ContentType = request.GetContentType()
	}
	return buildFrame(head, response, nil)
}

func encodeErrorFrameCode(head frameHead, request *trpcpb.RequestProtocol, funcRet int, message string) []byte {
	response := &trpcpb.ResponseProtocol{
		Version: request.GetVersion(), CallType: request.GetCallType(),
		RequestId: request.GetRequestId(), MessageType: request.GetMessageType(),
		ContentType: request.GetContentType(), FuncRet: int32(funcRet), ErrorMsg: []byte(message),
	}
	return buildFrame(head, response, nil)
}

func buildFrame(head frameHead, response *trpcpb.ResponseProtocol, body []byte) []byte {
	header, _ := proto.Marshal(response)
	total := frameHeadLen + len(header) + len(body)
	frame := make([]byte, total)
	binary.BigEndian.PutUint16(frame[:2], magicValue)
	frame[2] = unaryFrame
	frame[3] = head.streamFrameType
	binary.BigEndian.PutUint32(frame[4:8], uint32(total))
	binary.BigEndian.PutUint16(frame[8:10], uint16(len(header)))
	binary.BigEndian.PutUint32(frame[10:14], head.streamID)
	frame[14] = head.protocolVersion
	frame[15] = head.reserved
	copy(frame[frameHeadLen:], header)
	copy(frame[frameHeadLen+len(header):], body)
	return frame
}

// ---- 响应 JSON 归一化：适配旧 proto 与旧 JSON 适配器之间的类型差异 ----

var timestampName = protoreflect.FullName("google.protobuf.Timestamp")
var durationName = protoreflect.FullName("google.protobuf.Duration")

func coerceMessage(descriptor protoreflect.MessageDescriptor, value any) any {
	object, ok := value.(map[string]any)
	if !ok {
		return value
	}
	fields := descriptor.Fields()
	out := make(map[string]any, len(object))
	for key, item := range object {
		field := fields.ByName(protoreflect.Name(key))
		if field == nil {
			field = fields.ByJSONName(key)
		}
		if field == nil {
			continue
		}
		coerced, ok := coerceField(field, item)
		if ok {
			out[key] = coerced
		}
	}
	return out
}

func coerceField(field protoreflect.FieldDescriptor, value any) (any, bool) {
	if value == nil {
		return nil, false
	}
	if field.IsList() {
		list, ok := value.([]any)
		if !ok {
			return nil, false
		}
		out := make([]any, 0, len(list))
		for _, item := range list {
			if coerced, ok := coerceScalar(field, item); ok {
				out = append(out, coerced)
			}
		}
		return out, true
	}
	if field.IsMap() {
		object, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		out := make(map[string]any, len(object))
		for key, item := range object {
			if coerced, ok := coerceScalar(field.MapValue(), item); ok {
				out[key] = coerced
			}
		}
		return out, true
	}
	return coerceScalar(field, value)
}

func coerceScalar(field protoreflect.FieldDescriptor, value any) (any, bool) {
	if field.Message() != nil {
		fullName := field.Message().FullName()
		if fullName == timestampName {
			return coerceTimestamp(value)
		}
		if fullName == durationName {
			return coerceDuration(value)
		}
		return coerceMessage(field.Message(), value), true
	}
	switch field.Kind() {
	case protoreflect.StringKind:
		switch typed := value.(type) {
		case string:
			return typed, true
		case float64:
			return strconv.FormatFloat(typed, 'f', -1, 64), true
		case bool:
			return strconv.FormatBool(typed), true
		case json.Number:
			return typed.String(), true
		}
		return nil, false
	case protoreflect.BoolKind:
		switch typed := value.(type) {
		case bool:
			return typed, true
		case string:
			parsed, err := strconv.ParseBool(typed)
			return parsed, err == nil
		case float64:
			return typed != 0, true
		}
		return nil, false
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		switch typed := value.(type) {
		case float64:
			return int64(typed), true
		case string:
			if parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64); err == nil {
				return parsed, true
			}
		case json.Number:
			if parsed, err := typed.Int64(); err == nil {
				return parsed, true
			}
		}
		return nil, false
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		switch typed := value.(type) {
		case float64:
			if typed >= 0 {
				return uint64(typed), true
			}
		case string:
			if parsed, err := strconv.ParseUint(strings.TrimSpace(typed), 10, 64); err == nil {
				return parsed, true
			}
		case json.Number:
			if parsed, err := strconv.ParseUint(typed.String(), 10, 64); err == nil {
				return parsed, true
			}
		}
		return nil, false
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		switch typed := value.(type) {
		case float64:
			return typed, true
		case string:
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64); err == nil {
				return parsed, true
			}
		case json.Number:
			if parsed, err := typed.Float64(); err == nil {
				return parsed, true
			}
		}
		return nil, false
	case protoreflect.EnumKind:
		return coerceEnum(field.Enum(), value)
	case protoreflect.BytesKind:
		if text, ok := value.(string); ok {
			return text, true
		}
		return nil, false
	}
	return value, true
}

func coerceEnum(enum protoreflect.EnumDescriptor, value any) (any, bool) {
	switch typed := value.(type) {
	case float64:
		return int32(typed), true
	case string:
		if typed == "" {
			return nil, false
		}
		if parsed, err := strconv.ParseInt(typed, 10, 32); err == nil {
			return int32(parsed), true
		}
		values := enum.Values()
		for index := 0; index < values.Len(); index++ {
			if strings.EqualFold(string(values.Get(index).Name()), typed) {
				return int32(values.Get(index).Number()), true
			}
		}
		aliases := map[string]string{
			"x86_64": "X86_64", "amd64": "X86_64",
			"aarch64": "AARCH64", "arm64": "AARCH64",
			"noarch": "NOARCH",
		}
		target := strings.ToUpper(strings.ReplaceAll(typed, "-", "_"))
		if alias, ok := aliases[strings.ToLower(typed)]; ok {
			target = alias
		}
		for index := 0; index < values.Len(); index++ {
			name := string(values.Get(index).Name())
			if strings.HasSuffix(strings.ToUpper(name), target) {
				return int32(values.Get(index).Number()), true
			}
		}
		if display, ok := legacyEnumValue(enum.FullName(), strings.ToLower(typed)); ok {
			return display, true
		}
		return nil, false
	}
	return nil, false
}

func legacyEnumValue(enum protoreflect.FullName, text string) (int32, bool) {
	known := map[string]map[string]int32{
		"trpc.ocmanager.footstone.InstanceStatus": {
			"init": 1, "online": 2, "offline": 3,
		},
		"trpc.ocmanager.repository.RepositoryTaskStatus": {
			"pending": 1, "running": 2, "cancel_requested": 3, "canceled": 4,
			"success": 5, "failed": 6, "partial_success": 7,
		},
		"trpc.ocmanager.repository.RepositoryTaskType": {
			"sync": 1, "upload": 2, "delete_package": 3, "rebuild_metadata": 4,
			"delete_repository": 5, "publish": 6, "validate": 7, "distribute": 8,
			"migrate_repository": 9, "node_install": 10, "package_install": 11,
			"inventory_import": 12,
		},
	}
	if values, ok := known[string(enum)]; ok {
		if number, ok := values[text]; ok {
			return number, true
		}
	}
	return 0, false
}

func coerceTimestamp(value any) (any, bool) {
	switch typed := value.(type) {
	case string:
		if typed == "" {
			return nil, false
		}
		if _, err := time.Parse(time.RFC3339Nano, typed); err == nil {
			return typed, true
		}
		if seconds, err := strconv.ParseInt(typed, 10, 64); err == nil {
			return time.Unix(seconds, 0).UTC().Format(time.RFC3339Nano), true
		}
		return nil, false
	case float64:
		seconds := int64(typed)
		nanos := int64((typed - float64(seconds)) * 1e9)
		return time.Unix(seconds, nanos).UTC().Format(time.RFC3339Nano), true
	case json.Number:
		if seconds, err := typed.Int64(); err == nil {
			return time.Unix(seconds, 0).UTC().Format(time.RFC3339Nano), true
		}
	case map[string]any:
		return typed, true
	}
	return nil, false
}

func coerceDuration(value any) (any, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case float64:
		return fmt.Sprintf("%.9fs", typed), true
	case json.Number:
		return typed.String() + "s", true
	case map[string]any:
		return typed, true
	}
	return nil, false
}
func loadDescriptors() (*protoregistry.Files, map[string]protoreflect.ServiceDescriptor, error) {
	fdset := &descriptorpb.FileDescriptorSet{}
	if err := proto.Unmarshal(descriptorBytes, fdset); err != nil {
		return nil, nil, fmt.Errorf("trpc gateway: decode descriptor set: %w", err)
	}
	files, err := protodesc.NewFiles(fdset)
	if err != nil {
		return nil, nil, fmt.Errorf("trpc gateway: build descriptor files: %w", err)
	}
	services := map[string]protoreflect.ServiceDescriptor{}
	files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		for index := 0; index < fd.Services().Len(); index++ {
			service := fd.Services().Get(index)
			services[string(service.FullName())] = service
		}
		return true
	})
	if len(services) == 0 {
		return nil, nil, errNoDescriptor
	}
	return files, services, nil
}

func (g *Gateway) buildTLSConfig() (*tls.Config, error) {
	if g.tlsCertFile == "" || g.tlsKeyFile == "" {
		return nil, errors.New("trpc gateway: both TLSCertFile and TLSKeyFile are required")
	}
	certificate, err := tls.LoadX509KeyPair(g.tlsCertFile, g.tlsKeyFile)
	if err != nil {
		return nil, fmt.Errorf("trpc gateway: load server certificate: %w", err)
	}
	config := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	}
	if g.clientCAFile != "" {
		caPEM, err := os.ReadFile(g.clientCAFile)
		if err != nil {
			return nil, fmt.Errorf("trpc gateway: read client CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("trpc gateway: client CA contains no certificate")
		}
		config.ClientCAs = pool
		if g.requireCert {
			config.ClientAuth = tls.RequireAndVerifyClientCert
		} else {
			config.ClientAuth = tls.VerifyClientCertIfGiven
		}
	}
	return config, nil
}
