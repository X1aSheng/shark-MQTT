package broker

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/X1aSheng/shark-mqtt/config"
)

func TestNewMQTTServer(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = ":0" // random port
	srv := NewMQTTServer(cfg)
	if srv == nil {
		t.Fatal("NewMQTTServer returned nil")
	}
	if srv.handler != nil {
		t.Error("expected nil handler by default")
	}
	if srv.ConnCount() != 0 {
		t.Errorf("expected 0 connections, got %d", srv.ConnCount())
	}
}

func TestServerStartStop(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = ":0"
	srv := NewMQTTServer(cfg)

	if err := srv.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	if srv.Addr() == nil {
		t.Fatal("expected non-nil Addr after Start")
	}

	srv.Stop()
}

func TestServerStartFailureRollsBackAndAllowsRetry(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.WSListenAddr = occupied.Addr().String()
	srv := NewMQTTServer(cfg)
	if err := srv.Start(); err == nil {
		t.Fatal("Start succeeded with an occupied WebSocket address")
	}
	if srv.started.Load() {
		t.Fatal("server remains marked started after failed startup")
	}
	if srv.Addr() != nil || len(srv.Addrs()) != 0 || srv.WSAddr() != nil {
		t.Fatal("failed startup left listener addresses published")
	}

	cfg.WSListenAddr = ""
	if err := srv.Start(); err != nil {
		t.Fatalf("Start after correcting configuration failed: %v", err)
	}
	srv.Stop()
}

func TestServerAddressAccessDuringLifecycle(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.WSListenAddr = "127.0.0.1:0"
	srv := NewMQTTServer(cfg)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 2 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
					_ = srv.Addr()
					_ = srv.Addrs()
					_ = srv.WSAddr()
				}
			}
		}()
	}

	for range 3 {
		srv.Stop()
		if err := srv.Start(); err != nil {
			close(done)
			readers.Wait()
			t.Fatalf("Start during repeated lifecycle: %v", err)
		}
	}
	srv.Stop()
	close(done)
	readers.Wait()
}

func TestServerMaxConnections(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = ":0"
	cfg.MaxConnections = 1
	srv := NewMQTTServer(cfg)

	// Use a blocking handler to keep connection alive
	blocking := &blockingHandler{done: make(chan struct{})}
	srv.SetHandler(blocking)

	if err := srv.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer srv.Stop()
	defer close(blocking.done)

	addr := srv.Addr()

	// First connection
	conn1, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatalf("Dial error: %v", err)
	}
	defer conn1.Close()

	// Small delay to let the server register the connection
	time.Sleep(50 * time.Millisecond)

	if srv.ConnCount() != 1 {
		t.Errorf("expected 1 connection, got %d", srv.ConnCount())
	}
}

type blockingHandler struct {
	done chan struct{}
}

func (h *blockingHandler) HandleConnection(ctx context.Context, c *Conn) error {
	<-h.done
	return nil
}

func TestServerSetHandler(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = ":0"
	srv := NewMQTTServer(cfg)

	handler := &mockHandler{}
	srv.SetHandler(handler)

	if srv.handler == nil {
		t.Fatal("expected handler to be set")
	}
}

type mockHandler struct{}

func (h *mockHandler) HandleConnection(ctx context.Context, c *Conn) error {
	return nil
}
