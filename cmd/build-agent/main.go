package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/deploypop/server/internal/agent"
	"github.com/deploypop/server/internal/build"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cfg, err := build.Load(os.Getenv("DEPLOYPOP_AGENT_CONFIG"))
	if err != nil {
		log.Fatal(err)
	}
	a := agent.Agent{AssetApp: os.Getenv("DEPLOYPOP_ASSET_APP"), Config: cfg, Address: os.Getenv("DEPLOYPOP_AGENT_ADDR"), Root: os.Getenv("DEPLOYPOP_BUILD_DIR")}
	if err := a.Run(ctx); err != nil {
		log.Fatal("invalid build configuration or claim")
	}
}
