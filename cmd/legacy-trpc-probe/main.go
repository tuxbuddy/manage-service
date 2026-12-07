// legacy-trpc-probe 是旧 tRPC 二进制网关的兼容性探针。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/tuxbuddy/manage-service/internal/transport/legacytrpc/trpcwire"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:19090", "legacy tRPC gateway address")
	service := flag.String("service", "", "service full name")
	method := flag.String("method", "", "method name")
	input := flag.String("json", "{}", "request JSON")
	token := flag.String("token", "", "legacy auth token")
	timeout := flag.Duration("timeout", 15*time.Second, "request timeout")
	flag.Parse()
	if *service == "" || *method == "" {
		fmt.Fprintln(os.Stderr, "-service and -method are required")
		os.Exit(2)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(*input), &payload); err != nil {
		fmt.Fprintf(os.Stderr, "invalid -json: %v\n", err)
		os.Exit(2)
	}
	client, err := trpcwire.Dial(*addr, *timeout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial: %v\n", err)
		os.Exit(1)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	result, err := client.Call(ctx, *service, *method, payload, *token)
	if err != nil {
		fmt.Fprintf(os.Stderr, "call: %v\n", err)
		os.Exit(1)
	}
	encoded, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(encoded))
}
