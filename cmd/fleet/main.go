// fleet runs on the private administrator console. No tenant-facing listener.
// Credentials are read from stdin, never command arguments.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/deploypop/server/internal/platform"
	"github.com/deploypop/server/internal/postgres"
	"github.com/deploypop/server/internal/publisher"
	"io"
	"os"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fleet operation refused or unavailable")
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) < 2 {
		return errors.New("missing command")
	}
	cmd := os.Args[1]
	var m platform.Member
	f := flag.NewFlagSet(cmd, flag.ContinueOnError)
	f.StringVar(&m.Name, "name", "", "node name")
	roles := f.String("roles", "", "manage,build,run")
	f.IntVar(&m.Capacity, "capacity", 1, "capacity units")
	f.StringVar(&m.Cluster, "cluster", "", "Swarm cluster ID")
	f.StringVar(&m.Swarm, "swarm", "", "Swarm node ID")
	seq := f.Int64("seq", 0, "monotonic heartbeat sequence")
	free := f.Int("free", 0, "available units")
	if f.Parse(os.Args[2:]) != nil || f.NArg() != 0 {
		return platform.ErrFenced
	}
	m.Roles = platform.ParseRoles(*roles)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	db, err := postgres.Open(ctx, os.Getenv("DEPLOYPOP_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer db.Close()
	if err = db.Ready(ctx); err != nil {
		return err
	}
	var result any
	switch cmd {
	case "init", "invite":
		result, err = platform.Invite(ctx, db, m, cmd == "init")
	case "join", "heartbeat":
		var key string
		if json.NewDecoder(io.LimitReader(os.Stdin, 1024)).Decode(&key) != nil {
			return platform.ErrFenced
		}
		if cmd == "join" {
			result, err = platform.Join(ctx, db, m.Name, key)
		} else {
			return (platform.Credential{Name: m.Name, Key: key}).Heartbeat(ctx, db, *seq, *free)
		}
	case "bind", "backup", "restore":
		var t publisher.Transfer
		if json.NewDecoder(io.LimitReader(os.Stdin, 1<<20)).Decode(&t) != nil {
			return platform.ErrFenced
		}
		if cmd == "bind" {
			return t.Bind(ctx, db)
		}
		if cmd == "backup" {
			return t.Backup(ctx, db)
		}
		return t.Restore(ctx, db)
	case "nodes":
		result, err = platform.Nodes(ctx, db)
	default:
		return platform.Change(ctx, db, m.Name, cmd)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
