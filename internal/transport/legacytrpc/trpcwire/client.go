package trpcwire

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
	trpcpb "trpc.group/trpc/trpc-protocol/pb/go/trpc"
)

// Client 是旧 tRPC unary 协议的最小客户端，供兼容性探针和 E2E 使用。
type Client struct {
	services map[string]protoreflect.ServiceDescriptor
	conn     net.Conn
	reader   io.Reader
}

// Dial 连接旧 tRPC 网关。
func Dial(addr string, timeout time.Duration) (*Client, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	_, services, err := loadDescriptors()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &Client{services: services, conn: conn, reader: conn}, nil
}

// Close 关闭连接。
func (c *Client) Close() error { return c.conn.Close() }

// Call 调用一个旧 tRPC 方法并返回响应 JSON。
func (c *Client) Call(ctx context.Context, serviceName, methodName string,
	input map[string]any, token string,
) (map[string]any, error) {
	service := c.services[serviceName]
	if service == nil && strings.HasPrefix(serviceName, "trpc.manage.") {
		// 品牌前缀归一：descriptors 的契约名以 ocmanager 为准，manage 前缀
		// （控制面改名）回落查同一份描述——方法 IO 形状是同一套契约。
		service = c.services["trpc.ocmanager."+strings.TrimPrefix(serviceName, "trpc.manage.")]
	}
	if service == nil {
		return nil, fmt.Errorf("service %q not found", serviceName)
	}
	method := service.Methods().ByName(protoreflect.Name(methodName))
	if method == nil {
		return nil, fmt.Errorf("method %q not found", methodName)
	}
	raw, _ := json.Marshal(input)
	message := dynamicpb.NewMessage(method.Input())
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, message); err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	body, err := proto.Marshal(message)
	if err != nil {
		return nil, err
	}
	trans := map[string][]byte{}
	if token != "" {
		trans["X-Token"] = []byte(token)
	}
	request := &trpcpb.RequestProtocol{
		Version: 0, CallType: uint32(trpcpb.TrpcCallType_TRPC_UNARY_CALL), RequestId: 1,
		Callee: []byte(serviceName), Func: []byte("/" + serviceName + "/" + methodName),
		ContentType: uint32(trpcpb.TrpcContentEncodeType_TRPC_PROTO_ENCODE), TransInfo: trans,
	}
	header, _ := proto.Marshal(request)
	total := frameHeadLen + len(header) + len(body)
	frame := make([]byte, total)
	binary.BigEndian.PutUint16(frame[:2], magicValue)
	frame[2] = unaryFrame
	binary.BigEndian.PutUint32(frame[4:8], uint32(total))
	binary.BigEndian.PutUint16(frame[8:10], uint16(len(header)))
	binary.BigEndian.PutUint32(frame[10:14], 1)
	copy(frame[frameHeadLen:], header)
	copy(frame[frameHeadLen+len(header):], body)
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(deadline)
	}
	if _, err := c.conn.Write(frame); err != nil {
		return nil, err
	}
	responseFrame, err := readFrame(c.reader)
	if err != nil {
		return nil, err
	}
	responseHeaderLen := int(binary.BigEndian.Uint16(responseFrame[8:10]))
	response := &trpcpb.ResponseProtocol{}
	if err := proto.Unmarshal(responseFrame[frameHeadLen:frameHeadLen+responseHeaderLen], response); err != nil {
		return nil, err
	}
	if response.GetRet() != 0 {
		return nil, fmt.Errorf("tRPC ret %d: %s", response.GetRet(), string(response.GetErrorMsg()))
	}
	if response.GetFuncRet() != 0 {
		return nil, fmt.Errorf("legacy error %d: %s", response.GetFuncRet(), string(response.GetErrorMsg()))
	}
	output := dynamicpb.NewMessage(method.Output())
	responseBody := responseFrame[frameHeadLen+responseHeaderLen:]
	if len(responseBody) > 0 {
		if err := proto.Unmarshal(responseBody, output); err != nil {
			return nil, err
		}
	}
	normalized, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(output)
	if err != nil {
		return nil, err
	}
	result := map[string]any{}
	if err := json.Unmarshal(normalized, &result); err != nil {
		return nil, err
	}
	return result, nil
}

var errNoDescriptor = errors.New("trpcwire: no descriptors")
