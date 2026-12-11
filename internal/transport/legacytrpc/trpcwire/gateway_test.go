package trpcwire

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
	trpcpb "trpc.group/trpc/trpc-protocol/pb/go/trpc"
)

func newTestGateway(t *testing.T, handler http.HandlerFunc) *Gateway {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	gateway, err := New(Config{BaseURL: server.URL, DefaultToken: "default-token"})
	if err != nil {
		t.Fatalf("new gateway: %v", err)
	}
	if gateway.ServiceCount() < 10 {
		t.Fatalf("service count = %d", gateway.ServiceCount())
	}
	return gateway
}

func buildRequestFrame(t *testing.T, gateway *Gateway, serviceName, methodName string,
	input map[string]any, headers map[string][]byte,
) []byte {
	t.Helper()
	service := gateway.services[serviceName]
	if service == nil {
		t.Fatalf("service %s not found", serviceName)
	}
	method := service.Methods().ByName(protoreflect.Name(methodName))
	if method == nil {
		t.Fatalf("method %s not found", methodName)
	}
	raw, _ := json.Marshal(input)
	message := dynamicpb.NewMessage(method.Input())
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, message); err != nil {
		t.Fatalf("decode input: %v", err)
	}
	body, err := proto.Marshal(message)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	return buildFrameWithFunc(serviceName, "/"+serviceName+"/"+methodName, body, headers)
}

func buildFrameWithFunc(serviceName, funcName string, body []byte, headers map[string][]byte) []byte {
	request := &trpcpb.RequestProtocol{
		Version: 0, CallType: 0, RequestId: 42, Callee: []byte(serviceName),
		Func: []byte(funcName), ContentType: 0, TransInfo: headers,
	}
	header, _ := proto.Marshal(request)
	total := frameHeadLen + len(header) + len(body)
	frame := make([]byte, total)
	binary.BigEndian.PutUint16(frame[:2], magicValue)
	frame[2] = unaryFrame
	binary.BigEndian.PutUint32(frame[4:8], uint32(total))
	binary.BigEndian.PutUint16(frame[8:10], uint16(len(header)))
	binary.BigEndian.PutUint32(frame[10:14], 42)
	copy(frame[frameHeadLen:], header)
	copy(frame[frameHeadLen+len(header):], body)
	return frame
}

func mustHandle(t *testing.T, gateway *Gateway, frame []byte) []byte {
	t.Helper()
	response, oneway, err := gateway.handleFrame(context.Background(), frame)
	if err != nil {
		t.Fatalf("handle frame: %v", err)
	}
	if oneway {
		t.Fatal("unexpected oneway response")
	}
	return response
}

func decodeResponseFrame(t *testing.T, gateway *Gateway, serviceName, methodName string,
	frame []byte,
) (*trpcpb.ResponseProtocol, *dynamicpb.Message) {
	t.Helper()
	if len(frame) < frameHeadLen {
		t.Fatalf("response too short: %d", len(frame))
	}
	headerLen := int(binary.BigEndian.Uint16(frame[8:10]))
	response := &trpcpb.ResponseProtocol{}
	if err := proto.Unmarshal(frame[frameHeadLen:frameHeadLen+headerLen], response); err != nil {
		t.Fatalf("decode response header: %v", err)
	}
	service := gateway.services[serviceName]
	method := service.Methods().ByName(protoreflect.Name(methodName))
	output := dynamicpb.NewMessage(method.Output())
	body := frame[frameHeadLen+headerLen:]
	if len(body) > 0 {
		if err := proto.Unmarshal(body, output); err != nil {
			t.Fatalf("decode response body: %v", err)
		}
	}
	return response, output
}

func TestGatewayInvokesLegacyAdapterAndCoercesResponse(t *testing.T) {
	gateway := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/trpc.ocmanager.repository.RepositoryService/ListRepositories" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("X-Token"); got != "jwt-token" {
			t.Errorf("X-Token = %q", got)
		}
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"project_id"`) {
			t.Errorf("request body = %s", raw)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"repositories":[{"id":7,"name":"repo-a",` +
			`"architecture":"x86_64","created_at":1796600000}],` +
			`"page_response":{"count":1,"page_number":1,"page_size":20}}}`))
	})
	frame := buildRequestFrame(t, gateway, "trpc.ocmanager.repository.RepositoryService",
		"ListRepositories", map[string]any{"project_id": 1, "page": 1, "page_size": 20},
		map[string][]byte{"X-Token": []byte("jwt-token")})
	response, output := decodeResponseFrame(t, gateway, "trpc.ocmanager.repository.RepositoryService",
		"ListRepositories", mustHandle(t, gateway, frame))
	if response.GetRet() != 0 || response.GetFuncRet() != 0 {
		t.Fatalf("response = %v", response)
	}
	raw, _ := protojson.MarshalOptions{UseProtoNames: true}.Marshal(output)
	text := string(raw)
	if !strings.Contains(text, `"id":"7"`) || !strings.Contains(text, `"count":"1"`) {
		t.Fatalf("response JSON = %s", text)
	}
	if !strings.Contains(text, `"created_at":"2026-12-06T23:33:20Z"`) {
		t.Fatalf("timestamp not normalized: %s", text)
	}
}

func TestGatewayBusinessErrorUsesFuncRet(t *testing.T) {
	gateway := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":false,"return_code":400003,"error_message":"bad request"}`))
	})
	frame := buildRequestFrame(t, gateway, "trpc.ocmanager.repository.RepositoryService",
		"ListRepositories", map[string]any{"project_id": 1}, nil)
	response, _ := decodeResponseFrame(t, gateway, "trpc.ocmanager.repository.RepositoryService",
		"ListRepositories", mustHandle(t, gateway, frame))
	if response.GetRet() != 0 || response.GetFuncRet() != 400003 ||
		!strings.Contains(string(response.GetErrorMsg()), "bad request") {
		t.Fatalf("response = %v", response)
	}
}

func TestGatewayUnknownMethodReturnsNoFunc(t *testing.T) {
	gateway := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("backend should not be called")
	})
	frame := buildFrameWithFunc("trpc.ocmanager.repository.RepositoryService",
		"/trpc.ocmanager.repository.RepositoryService/NoSuchMethod", nil, nil)
	response := &trpcpb.ResponseProtocol{}
	headerLen := int(binary.BigEndian.Uint16(frame[8:10]))
	_ = proto.Unmarshal(frame[frameHeadLen:frameHeadLen+headerLen], response)
	_ = response
	out := mustHandle(t, gateway, frame)
	_ = out
	// 重新解析响应头，校验 Ret = NOFUNC。
	respHeaderLen := int(binary.BigEndian.Uint16(out[8:10]))
	parsed := &trpcpb.ResponseProtocol{}
	if err := proto.Unmarshal(out[frameHeadLen:frameHeadLen+respHeaderLen], parsed); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if parsed.GetRet() != int32(trpcpb.TrpcRetCode_TRPC_SERVER_NOFUNC_ERR) {
		t.Fatalf("ret = %d", parsed.GetRet())
	}
}

func TestAllLegacyMethodsAreUnary(t *testing.T) {
	gateway := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("backend should not be called")
	})
	for name, service := range gateway.services {
		methods := service.Methods()
		for index := 0; index < methods.Len(); index++ {
			method := methods.Get(index)
			if method.IsStreamingClient() || method.IsStreamingServer() {
				t.Fatalf("legacy method %s/%s is streaming", name, method.Name())
			}
		}
	}
}

func TestStreamingFrameRejected(t *testing.T) {
	gateway := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("backend should not be called")
	})
	frame := buildFrameWithFunc("trpc.ocmanager.common.NullService",
		"/trpc.ocmanager.common.NullService/Ping", nil, nil)
	frame[2] = 1 // TRPC_STREAM_FRAME
	out := mustHandle(t, gateway, frame)
	headerLen := int(binary.BigEndian.Uint16(out[8:10]))
	response := &trpcpb.ResponseProtocol{}
	if err := proto.Unmarshal(out[frameHeadLen:frameHeadLen+headerLen], response); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if response.GetRet() != int32(trpcpb.TrpcRetCode_TRPC_SERVER_DECODE_ERR) {
		t.Fatalf("ret = %d", response.GetRet())
	}
}

// TestResolveServiceManageAlias：品牌前缀归一——descriptors 契约名是
// ocmanager，manage 前缀（控制面/前端改名）入站时落到同一份描述。
func TestResolveServiceManageAlias(t *testing.T) {
	g := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	svc, resolved, ok := g.resolveService("trpc.manage.common.NullService")
	if !ok || svc == nil {
		t.Fatal("manage prefix must resolve via alias to ocmanager descriptors")
	}
	if resolved != "trpc.manage.common.NullService" {
		t.Fatalf("resolved name should stay the inbound name, got %q", resolved)
	}
	if _, _, ok := g.resolveService("trpc.manage.no.such.Service"); ok {
		t.Fatal("unknown service must not resolve")
	}
}
