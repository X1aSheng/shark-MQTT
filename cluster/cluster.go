// Package cluster provides the in-process foundations for a Shark-MQTT cluster.
// Network transport and member discovery adapters are separate from these
// concurrency-safe state machines.
package cluster

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Node describes one broker node.
type Node struct {
	ID       string
	Address  string
	Healthy  bool
	LastSeen time.Time
}

// Discovery exposes cluster membership.
type Discovery interface {
	Members(ctx context.Context) ([]Node, error)
}

// StaticDiscovery returns a fixed, immutable member set.
type StaticDiscovery struct {
	nodes []Node
}

func NewStaticDiscovery(nodes ...Node) *StaticDiscovery {
	return &StaticDiscovery{nodes: append([]Node(nil), nodes...)}
}

func (d *StaticDiscovery) Members(context.Context) ([]Node, error) {
	return append([]Node(nil), d.nodes...), nil
}

// RouteTable maps MQTT subscription filters to the nodes that own matching
// subscribers. It is intentionally independent of network transport.
type RouteTable struct {
	mu     sync.RWMutex
	routes map[string]map[string]struct{}
}

func NewRouteTable() *RouteTable {
	return &RouteTable{routes: make(map[string]map[string]struct{})}
}

func (r *RouteTable) Add(filter, nodeID string) {
	if r == nil || filter == "" || nodeID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	nodes := r.routes[filter]
	if nodes == nil {
		nodes = make(map[string]struct{})
		r.routes[filter] = nodes
	}
	nodes[nodeID] = struct{}{}
}

func (r *RouteTable) Remove(filter, nodeID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	nodes := r.routes[filter]
	delete(nodes, nodeID)
	if len(nodes) == 0 {
		delete(r.routes, filter)
	}
}

func (r *RouteTable) RemoveNode(nodeID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for filter, nodes := range r.routes {
		delete(nodes, nodeID)
		if len(nodes) == 0 {
			delete(r.routes, filter)
		}
	}
}

func (r *RouteTable) Nodes(filter string) []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	nodes := make([]string, 0, len(r.routes[filter]))
	for nodeID := range r.routes[filter] {
		nodes = append(nodes, nodeID)
	}
	sort.Strings(nodes)
	return nodes
}

// SessionLease grants one node ownership of a client session. Generation
// fencing prevents an old node from mutating state after ownership changes.
type SessionLease struct {
	NodeID     string
	Generation uint64
	ExpiresAt  time.Time
}

type SessionOwnership struct {
	mu     sync.Mutex
	leases map[string]SessionLease
}

func NewSessionOwnership() *SessionOwnership {
	return &SessionOwnership{leases: make(map[string]SessionLease)}
}

func (o *SessionOwnership) Acquire(clientID, nodeID string, ttl time.Duration, now time.Time) (SessionLease, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	current, exists := o.leases[clientID]
	if exists && current.ExpiresAt.After(now) && current.NodeID != nodeID {
		return SessionLease{}, false
	}
	generation := current.Generation + 1
	lease := SessionLease{NodeID: nodeID, Generation: generation, ExpiresAt: now.Add(ttl)}
	o.leases[clientID] = lease
	return lease, true
}

func (o *SessionOwnership) Renew(clientID string, lease SessionLease, ttl time.Duration, now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	current, exists := o.leases[clientID]
	if !exists || current.Generation != lease.Generation || current.NodeID != lease.NodeID {
		return false
	}
	current.ExpiresAt = now.Add(ttl)
	o.leases[clientID] = current
	return true
}

func (o *SessionOwnership) Release(clientID string, lease SessionLease) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	current, exists := o.leases[clientID]
	if !exists || current.Generation != lease.Generation || current.NodeID != lease.NodeID {
		return false
	}
	delete(o.leases, clientID)
	return true
}

// SharedRouter chooses one node per $share group in a stable round-robin
// order. It is a cluster-level scheduling primitive, not the network transport.
type SharedRouter struct {
	mu    sync.Mutex
	nodes map[string][]string
	next  map[string]int
}

func NewSharedRouter() *SharedRouter {
	return &SharedRouter{
		nodes: make(map[string][]string),
		next:  make(map[string]int),
	}
}

func (r *SharedRouter) SetMembers(group string, nodes []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	nodes = append([]string(nil), nodes...)
	sort.Strings(nodes)
	r.nodes[group] = nodes
	if r.next[group] >= len(nodes) {
		r.next[group] = 0
	}
}

func (r *SharedRouter) Choose(group string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	nodes := r.nodes[group]
	if len(nodes) == 0 {
		return "", false
	}
	i := r.next[group] % len(nodes)
	r.next[group] = i + 1
	return nodes[i], true
}
