package publisher

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestStaticPlacement(t *testing.T) {
	a, b := strings.Repeat("a", 25), strings.Repeat("b", 25)
	s := Swarm{Node: a, Cluster: "test", Workers: map[string]string{a: "first", b: "second"}}
	for _, j := range []Job{{Static: false}, {Static: true, SQLite: "db"}, {Static: true, AssetVersions: "data"}, {Static: true, Attach: "data"}, {Static: true, Engine: "mysql"}, {Static: true, ImportID: "pending"}} {
		j.Replicas = 5
		if j.copies() != 1 || s.constraint(j) != "node.id=="+a {
			t.Fatal("local state moved")
		}
	}
	j := Job{Static: true, Replicas: 2}
	if !strings.Contains(strings.Join(s.scheduling(j), " "), "node.labels.deploypop.pool==test --replicas 2 --replicas-max-per-node 1") {
		t.Fatal("unconstrained replicas")
	}
	target := Target{ID: "service"}
	for _, mode := range []string{"ok", "duplicate", "untrusted", "different-image", "missing"} {
		raw := b + "\n" + a
		if mode == "missing" {
			raw = a
		}
		result, err := s.observeTasks(t.Context(), j, target, "bound", raw, func(_ context.Context, args ...string) (string, error) {
			id := args[len(args)-1]
			node, image := id, "bound"
			switch mode {
			case "duplicate":
				node = a
			case "untrusted":
				node = "bad"
			case "different-image":
				image = "other"
			}
			return fmt.Sprintf(`{"ID":%q,"NodeID":%q,"ServiceID":"service","Status":{"State":"running"},"Spec":{"ContainerSpec":{"Image":%q}}}`, id, node, image), nil
		})
		if (err == nil) != (mode == "ok") || err == nil && result.Task != a+","+b {
			t.Fatal(mode, err)
		}
	}
}
func TestGatewayMembership(t *testing.T) {
	for _, count := range []int{1, 3, 7} {
		var s Swarm
		for i := range count {
			n := fmt.Sprintf("%025d", i)
			s.Gateways = append(s.Gateways, Edge{Node: n, Context: n, Container: "gw"})
		}
		nw := network{ID: "expected", Name: "dp-net-synthetic"}
		for _, down := range []bool{false, true} {
			err := s.attachEdges(t.Context(), func(_ context.Context, args ...string) (string, error) {
				if args[2] == "info" {
					if down || args[1] != s.Gateways[count-1].Node {
						return "untrusted", nil
					}
					return args[1], nil
				}
				if args[2] != "inspect" {
					return "", stale
				}
				return nw.ID, nil
			}, nw)
			if (err != nil) != down {
				t.Fatal(count, down, err)
			}
		}
	}
}
