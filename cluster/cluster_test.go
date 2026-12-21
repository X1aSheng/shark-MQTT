package cluster

import (
	"context"
	"testing"
	"time"
)

func TestStaticDiscoveryAndRouteTable(t *testing.T) {
	d := NewStaticDiscovery(
		Node{ID: "node-a", Address: "10.0.0.1", Healthy: true},
		Node{ID: "node-b", Address: "10.0.0.2", Healthy: true},
	)
	nodes, err := d.Members(context.Background())
	if err != nil {
		t.Fatalf("Members: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("members = %d, want 2", len(nodes))
	}

	routes := NewRouteTable()
	routes.Add("sensors/+", "node-b")
	routes.Add("sensors/+", "node-a")
	routes.Add("alerts/#", "node-a")
	if got := routes.Nodes("sensors/+"); len(got) != 2 || got[0] != "node-a" || got[1] != "node-b" {
		t.Errorf("Nodes(sensors/+) = %v", got)
	}
	routes.RemoveNode("node-a")
	if got := routes.Nodes("alerts/#"); len(got) != 0 {
		t.Errorf("alerts route remains: %v", got)
	}
}

func TestSessionOwnershipFencing(t *testing.T) {
	o := NewSessionOwnership()
	now := time.Unix(100, 0)
	a, ok := o.Acquire("device-1", "node-a", time.Minute, now)
	if !ok {
		t.Fatal("node-a lease not acquired")
	}
	if _, ok := o.Acquire("device-1", "node-b", time.Minute, now); ok {
		t.Fatal("second live lease acquired")
	}
	if !o.Renew("device-1", a, time.Minute, now.Add(time.Second)) {
		t.Fatal("lease renew failed")
	}
	if !o.Release("device-1", a) {
		t.Fatal("lease release failed")
	}
	if _, ok := o.Acquire("device-1", "node-b", time.Minute, now.Add(2*time.Minute)); !ok {
		t.Fatal("expired lease did not allow takeover")
	}
}

func TestSharedRouterRoundRobin(t *testing.T) {
	r := NewSharedRouter()
	r.SetMembers("worker", []string{"node-b", "node-a"})
	first, _ := r.Choose("worker")
	second, _ := r.Choose("worker")
	third, _ := r.Choose("worker")
	if first != "node-a" || second != "node-b" || third != "node-a" {
		t.Errorf("choices = %q, %q, %q", first, second, third)
	}
}
