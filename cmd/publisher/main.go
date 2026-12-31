package main

import (
	"context"
	"github.com/deploypop/server/internal/platform"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/deploypop/server/internal/config"
	"github.com/deploypop/server/internal/egress"
	"github.com/deploypop/server/internal/postgres"
	"github.com/deploypop/server/internal/publisher"
	"github.com/deploypop/server/internal/runtimecfg"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "https-egress" {
		egress.Run()
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "platform-dispatch" {
		if platform.Dispatch(os.Stdin, os.Stdout) != nil {
			os.Exit(1)
		}
		return
	}
	release, err := platform.Fence("publisher")
	if err != nil {
		log.Fatal("writer fenced")
	}
	defer release()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	dsn, err := config.DatabaseURL()
	if err != nil {
		log.Fatal("database configuration required")
	}
	db, err := postgres.Open(ctx, dsn)
	if err != nil {
		log.Fatal("database unavailable")
	}
	defer db.Close()
	if db.Ready(ctx) != nil {
		log.Fatal("database migrations required")
	}
	swarm := publisher.Swarm{AssetApp: os.Getenv("DEPLOYPOP_ASSET_APP"), ImportDir: os.Getenv("DEPLOYPOP_SOURCE_DIR"), WorkerContext: os.Getenv("DEPLOYPOP_WORKER_CONTEXT"), Registry: os.Getenv("DEPLOYPOP_REGISTRY"), Node: os.Getenv("DEPLOYPOP_RUN_NODE"), Cluster: os.Getenv("DEPLOYPOP_CLUSTER"), Gateway: os.Getenv("DEPLOYPOP_GATEWAY")}
	p, err := publisher.New(publisher.Queue{DB: db}, swarm, os.Getenv("DEPLOYPOP_SITE_SUFFIX"), os.Getenv("DEPLOYPOP_GATEWAY_ADDR"), os.Getenv("DEPLOYPOP_GATEWAY_CA"))
	if err != nil {
		log.Fatal(err)
	}
	p.ConfigKey, p.Swarm.Egress, err = runtimecfg.Profile(os.Getenv("DEPLOYPOP_RUNTIME_KEY_FILE"), os.Getenv("DEPLOYPOP_HTTPS_EGRESS"))
	if err != nil {
		log.Fatal("runtime key unavailable")
	}
	if file := os.Getenv("DEPLOYPOP_FLEET_CONFIG"); file != "" {
		if p.ServeFleet(ctx, file) != nil {
			log.Fatal("management unavailable or fenced")
		}
		return
	}
	go p.Monitor(ctx)
	go p.CleanDeleted(ctx)
	go p.ManageAvailability(ctx)
	p.Run(ctx)
}
