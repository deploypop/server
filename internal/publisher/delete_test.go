package publisher

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestDeleteResourceOwnership(t *testing.T) {
	const serviceID = "12345678-1234-4234-a234-123456789abc"
	id := strings.Repeat("a", 25)
	const op = "22000000-0000-0000-0000-000000000001"
	j := removal{Job: Job{Service: serviceID}, Operations: []string{op}, Targets: []string{op + ":" + id}}
	for _, test := range []struct {
		owner, operation, actual string
		ok                       bool
	}{
		{serviceID, op, id, true}, {"other", op, id, false}, {serviceID, "other", id, false}, {serviceID, op, strings.Repeat("b", 25), false},
	} {
		removed := false
		fake := func(ctx context.Context, args ...string) (string, error) {
			switch args[0] + " " + args[1] {
			case "service ls":
				return "dp-web-" + op, nil
			case "service inspect":
				return fmt.Sprintf(`{"ID":"%s","Spec":{"Name":"dp-web-%s","Labels":{"io.deploypop.service":"%s","io.deploypop.operation":"%s"}}}`, test.actual, op, test.owner, test.operation), nil
			case "service rm":
				if args[2] != id {
					t.Fatal("wrong target")
				}
				removed = true
			case "info --format":
				return "node", nil
			case "secret ls", "network ls", "volume ls":
			default:
				t.Fatal(args)
			}
			return "", nil
		}
		err := j.remove(t.Context(), Swarm{Node: "node"}, fake, fake)
		if removed != test.ok || (err == nil) != test.ok {
			t.Fatal("ownership check", test, removed, err)
		}
	}
}
func TestDeleteVolumeBinding(t *testing.T) {
	j := removal{Job: Job{Service: "12345678-1234-4234-a234-123456789abc", Volume: "22000000-0000-0000-0000-000000000001"}}
	for _, binding := range []string{j.Volume, "another"} {
		removed := false
		fake := func(ctx context.Context, args ...string) (string, error) {
			switch args[0] + " " + args[1] {
			case "service ls", "secret ls", "network ls":
			case "info --format":
				return "node", nil
			case "volume ls":
				return j.volumeName(), nil
			case "volume inspect":
				return fmt.Sprintf(`{"Name":"%s","Driver":"local","Scope":"local","Labels":{"io.deploypop.service":"%s","io.deploypop.binding":"%s"}}`, j.volumeName(), j.Service, binding), nil
			case "volume rm":
				removed = true
			default:
				t.Fatal(args)
			}
			return "", nil
		}
		err := j.remove(t.Context(), Swarm{Node: "node"}, fake, fake)
		if removed != (binding == j.Volume) || (err == nil) != removed {
			t.Fatal("volume binding", removed, err)
		}
	}
}
