package main

import (
	"log"
	"net/http"
	"os"
	"time"

	"github.com/deploypop/server/internal/gateway"
)

func main() {
	suffix := os.Getenv("DEPLOYPOP_SITE_SUFFIX")
	socket := os.Getenv("DEPLOYPOP_ROUTE_SOCKET")
	if suffix == "" || socket == "" {
		log.Fatal("missing route settings")
	}
	srv := http.Server{Addr: ":8443", Handler: gateway.Handler(suffix, gateway.Socket(socket)), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32768}
	log.Fatal(srv.ListenAndServeTLS(os.Getenv("DEPLOYPOP_TLS_CERT"), os.Getenv("DEPLOYPOP_TLS_KEY")))
}
