// manage-service 服务入口：oekit bootstrap 组合根 + Hertz RunServer。
package main

import (
	"os"

	"github.com/yi-nology/manage-service/cmd/server/bootstrap"
)

func main() {
	if err := bootstrap.Run(); err != nil {
		os.Exit(1)
	}
}
