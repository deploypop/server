// Command invite manages beta access on the control host without exposing
// addresses in process arguments, JSON logs or the public API.
package main

import (
	"bufio"
	"context"
	"fmt"
	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/config"
	"github.com/deploypop/server/internal/postgres"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: invite grant|status|revoke (one email on stdin)")
		os.Exit(2)
	}
	if !run(os.Args[1]) {
		fmt.Fprintln(os.Stderr, "invitation operation failed")
		os.Exit(1)
	}
}
func run(action string) bool {
	in := bufio.NewScanner(os.Stdin)
	if !in.Scan() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dsn, err := config.DatabaseURL()
	if err != nil {
		return false
	}
	db, err := postgres.Open(ctx, dsn)
	if err != nil {
		return false
	}
	defer db.Close()
	if db.Ready(ctx) != nil {
		return false
	}
	state, err := auth.Invite(ctx, db, action, in.Text())
	if err != nil {
		return false
	}
	fmt.Println(state)
	return true
}
