package main

import (
	"context"
	"encoding/json"
	"github.com/deploypop/server/internal/platform"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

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
	proxy, err := moduleProxy(hostedProfile, os.Getenv("DEPLOYPOP_GO_PROXY"), len(os.Args) > 1)
	if err != nil {
		log.Fatal(err)
	}
	a := agent.Agent{GoProxy: proxy, AssetApp: os.Getenv("DEPLOYPOP_ASSET_APP"), Config: cfg, Address: os.Getenv("DEPLOYPOP_AGENT_ADDR"), Root: os.Getenv("DEPLOYPOP_BUILD_DIR")}
	if len(os.Args) > 1 {
		if len(os.Args) != 3 || os.Args[1] != "platform" {
			log.Fatal("expected platform ROLE")
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		artifact, err := a.Platform(ctx, os.Args[2], os.Stdin)
		if err != nil {
			log.Fatal("platform build failed: ", err)
		}
		if json.NewEncoder(os.Stdout).Encode(artifact) != nil {
			log.Fatal("receipt failed")
		}
		return
	}
	release, err := platform.Fence("build-agent")
	if err != nil {
		log.Fatal("writer fenced")
	}
	defer release()
	if err := a.Run(ctx); err != nil {
		log.Fatal("invalid build configuration or claim")
	}
}
