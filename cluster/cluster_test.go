package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	b, ok := o.Acquire("device-1", "node-b", time.Minute, now.Add(2*time.Minute))
	if !ok {
		t.Fatal("released lease did not allow takeover")
	}
	if b.Generation <= a.Generation {
		t.Errorf("generation after takeover = %d, want greater than %d", b.Generation, a.Generation)
	}
	if o.Release("device-1", a) {
		t.Error("stale owner released the new lease")
	}
	if o.Renew("device-1", a, time.Minute, now.Add(2*time.Minute)) {
		t.Error("stale owner renewed the new lease")
	}
	if o.Renew("device-1", b, time.Minute, b.ExpiresAt) {
		t.Error("expired lease was renewed")
	}
	if _, ok := o.Acquire("", "node-a", time.Minute, now); ok {
		t.Error("lease with empty client ID acquired")
	}
}

func TestSharedRouterRoundRobin(t *testing.T) {
	r := NewSharedRouter()
	r.SetMembers("worker", []string{"node-b", "node-a", "node-a"})
	first, _ := r.Choose("worker")
	second, _ := r.Choose("worker")
	third, _ := r.Choose("worker")
	if first != "node-a" || second != "node-b" || third != "node-a" {
		t.Errorf("choices = %q, %q, %q", first, second, third)
	}
}

type testReceiver struct {
	got PublishRequest
}

func (r *testReceiver) ReceiveClusterPublish(_ context.Context, req PublishRequest) error {
	r.got = req
	return nil
}

func TestHTTPRPCAuthenticationAndPublish(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	receiver := &testReceiver{}
	server, err := NewHTTPRPCServer(token, receiver)
	if err != nil {
		t.Fatalf("NewHTTPRPCServer: %v", err)
	}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	request := PublishRequest{
		MessageID: "node-a:1",
		Topic:     "sensors/room1/temp",
		Payload:   []byte("42.5"),
		QoS:       2,
	}
	body, _ := json.Marshal(request)

	for _, authorization := range []string{"", token, "Bearer wrong"} {
		req, _ := http.NewRequest(http.MethodPost, httpServer.URL+"/v1/publish", bytes.NewReader(body))
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("unauthorized request: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("authorization %q status = %d, want 401", authorization, resp.StatusCode)
		}
	}

	req, _ := http.NewRequest(http.MethodPost, httpServer.URL+"/v1/publish", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("authorized request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", resp.StatusCode)
	}
	if receiver.got.MessageID != request.MessageID || receiver.got.Topic != request.Topic ||
		string(receiver.got.Payload) != string(request.Payload) || receiver.got.QoS != request.QoS {
		t.Errorf("received = %+v, want %+v", receiver.got, request)
	}
}

func TestHTTPPeerAndRouteFanout(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	if _, err := NewHTTPPeer(Node{ID: "node-remote", Address: "http://broker.example.com"}, token, time.Second); err == nil {
		t.Fatal("remote cleartext HTTP peer accepted")
	}
	receiver := &testReceiver{}
	server, err := NewHTTPRPCServer(token, receiver)
	if err != nil {
		t.Fatalf("NewHTTPRPCServer: %v", err)
	}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	peer, err := NewHTTPPeer(Node{ID: "node-b", Address: httpServer.URL}, token, time.Second)
	if err != nil {
		t.Fatalf("NewHTTPPeer: %v", err)
	}
	routes := NewRouteTable()
	routes.Add("sensors/+", "node-b")
	routes.Add("alerts/#", "node-b")
	routes.Add("alerts/#", "node-b")

	req := PublishRequest{MessageID: "node-a:2", Topic: "alerts/fire", Payload: []byte("x")}
	if err := Fanout(context.Background(), routes, req.Topic, req, map[string]*HTTPPeer{"node-b": peer}); err != nil {
		t.Fatalf("Fanout: %v", err)
	}
	if receiver.got.MessageID != req.MessageID {
		t.Errorf("received MessageID = %q, want %q", receiver.got.MessageID, req.MessageID)
	}
	if got := routes.NodesForTopic("sensors/room1"); len(got) != 1 || got[0] != "node-b" {
		t.Errorf("NodesForTopic sensors = %v", got)
	}
	if got := routes.NodesForTopic("$SYS/broker/uptime"); len(got) != 0 {
		t.Errorf("wildcard matched system topic: %v", got)
	}
	if err := Fanout(context.Background(), routes, "alerts/ok", req, map[string]*HTTPPeer{"node-b": peer}); err == nil {
		t.Error("Fanout accepted a route topic that differs from the envelope")
	}
}

func TestHTTPPeerSyncRoutesReplacesAtomically(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	server, err := NewHTTPRPCServer(token, &testReceiver{})
	if err != nil {
		t.Fatalf("NewHTTPRPCServer: %v", err)
	}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	peer, err := NewHTTPPeer(Node{ID: "node-b", Address: httpServer.URL}, token, time.Second)
	if err != nil {
		t.Fatalf("NewHTTPPeer: %v", err)
	}

	if err := peer.SyncRoutes(context.Background(), "node-a", []string{"sensors/+", "alerts/#"}); err != nil {
		t.Fatalf("SyncRoutes: %v", err)
	}
	if err := peer.SyncRoutes(context.Background(), "node-a", []string{"devices/#"}); err != nil {
		t.Fatalf("replace route snapshot: %v", err)
	}
	routes := server.Routes()
	if got := routes.FiltersForNode("node-a"); len(got) != 1 || got[0] != "devices/#" {
		t.Errorf("filters = %v, want [devices/#]", got)
	}
	if err := peer.SyncRoutes(context.Background(), "node-a", []string{"bad/#/filter"}); err == nil {
		t.Fatal("invalid route filter accepted")
	}
	if got := routes.FiltersForNode("node-a"); len(got) != 1 || got[0] != "devices/#" {
		t.Errorf("invalid snapshot partially changed routes: %v", got)
	}
}
