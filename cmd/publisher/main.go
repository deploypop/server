package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/deploypop/server/internal/config"
	"github.com/deploypop/server/internal/postgres"
	"github.com/deploypop/server/internal/publisher"
)

func main() {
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
	go p.Monitor(ctx)
	p.Run(ctx)
}
