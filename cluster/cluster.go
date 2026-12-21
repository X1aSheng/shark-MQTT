// Package cluster provides the in-process foundations for a Shark-MQTT cluster.
// Network transport and member discovery adapters are separate from these
// concurrency-safe state machines.
package cluster

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/X1aSheng/shark-mqtt/protocol"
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

// ReplaceNodeRoutes atomically replaces all filters currently registered by a
// node. It is the recovery primitive used after a peer restarts.
func (r *RouteTable) ReplaceNodeRoutes(nodeID string, filters []string) error {
	if r == nil || nodeID == "" {
		return errors.New("cluster: node ID is required")
	}
	for _, filter := range filters {
		if !protocol.ValidateTopicFilter(filter) {
			return fmt.Errorf("cluster: invalid topic filter %q", filter)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for filter, nodes := range r.routes {
		delete(nodes, nodeID)
		if len(nodes) == 0 {
			delete(r.routes, filter)
		}
	}
	for _, filter := range filters {
		nodes := r.routes[filter]
		if nodes == nil {
			nodes = make(map[string]struct{})
			r.routes[filter] = nodes
		}
		nodes[nodeID] = struct{}{}
	}
	return nil
}

// FiltersForNode returns the sorted filter snapshot for one node.
func (r *RouteTable) FiltersForNode(nodeID string) []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var filters []string
	for filter, nodes := range r.routes {
		if _, ok := nodes[nodeID]; ok {
			filters = append(filters, filter)
		}
	}
	sort.Strings(filters)
	return filters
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

// NodesForTopic returns the sorted set of nodes with a filter matching topic.
func (r *RouteTable) NodesForTopic(topic string) []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	matched := make(map[string]struct{})
	for filter, nodes := range r.routes {
		if protocol.MatchTopic(filter, topic) {
			for nodeID := range nodes {
				matched[nodeID] = struct{}{}
			}
		}
	}
	result := make([]string, 0, len(matched))
	for nodeID := range matched {
		result = append(result, nodeID)
	}
	sort.Strings(result)
	return result
}

// PublishRequest is the bounded, transport-neutral cluster publish envelope.
type PublishRequest struct {
	MessageID string `json:"message_id"`
	Topic     string `json:"topic"`
	Payload   []byte `json:"payload"`
	QoS       uint8  `json:"qos"`
	Retain    bool   `json:"retain"`
}

// Receiver handles publishes accepted from another broker node.
type Receiver interface {
	ReceiveClusterPublish(ctx context.Context, req PublishRequest) error
}

// HTTPRPCServer exposes the authenticated node-to-node publish endpoint.
// The listener must be private to the cluster network; the token is an
// additional peer-authentication layer, not a replacement for TLS/network ACLs.
type HTTPRPCServer struct {
	token    string
	receiver Receiver
	routes   *RouteTable
}

func NewHTTPRPCServer(token string, receiver Receiver) (*HTTPRPCServer, error) {
	if len(token) < 32 {
		return nil, errors.New("cluster: RPC token must contain at least 32 bytes")
	}
	if receiver == nil {
		return nil, errors.New("cluster: RPC receiver is required")
	}
	return &HTTPRPCServer{token: token, receiver: receiver, routes: NewRouteTable()}, nil
}

func (s *HTTPRPCServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/publish", s.handlePublish)
	mux.HandleFunc("PUT /v1/routes/{nodeID}", s.handleReplaceRoutes)
	return mux
}

func (s *HTTPRPCServer) handleReplaceRoutes(w http.ResponseWriter, r *http.Request) {
	if !authenticated(r, s.token) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	defer r.Body.Close()
	var req struct {
		Filters []string `json:"filters"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "invalid route snapshot", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		http.Error(w, "invalid route snapshot", http.StatusBadRequest)
		return
	}
	if err := s.routes.ReplaceNodeRoutes(r.PathValue("nodeID"), req.Filters); err != nil {
		http.Error(w, "invalid route snapshot", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Routes returns the server's route table for subscription snapshots and
// matching remote publications.
func (s *HTTPRPCServer) Routes() *RouteTable {
	if s == nil {
		return nil
	}
	return s.routes
}

func (s *HTTPRPCServer) handlePublish(w http.ResponseWriter, r *http.Request) {
	if !authenticated(r, s.token) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	defer r.Body.Close()
	var req PublishRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "invalid publish", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		http.Error(w, "invalid publish", http.StatusBadRequest)
		return
	}
	if req.MessageID == "" || req.Topic == "" || req.QoS > 2 || !protocol.ValidatePublishTopic(req.Topic) {
		http.Error(w, "invalid publish", http.StatusBadRequest)
		return
	}
	if err := s.receiver.ReceiveClusterPublish(r.Context(), req); err != nil {
		http.Error(w, "publish failed", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func authenticated(r *http.Request, token string) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return false
	}
	got := strings.TrimPrefix(auth, "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// HTTPPeer sends cluster publishes to one peer. Its client timeout is
// bounded, and redirects are disabled so credentials cannot be forwarded to
// an unrelated host.
type HTTPPeer struct {
	baseURL string
	token   string
	client  *http.Client
}

func NewHTTPPeer(node Node, token string, timeout time.Duration) (*HTTPPeer, error) {
	if len(token) < 32 {
		return nil, errors.New("cluster: RPC token must contain at least 32 bytes")
	}
	u, err := url.Parse(node.Address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme == "http" && !isLoopbackHost(u.Hostname())) {
		return nil, fmt.Errorf("cluster: invalid peer address %q", node.Address)
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}

	client := &http.Client{Timeout: timeout}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &HTTPPeer{baseURL: strings.TrimRight(node.Address, "/"), token: token, client: client}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *HTTPPeer) Publish(ctx context.Context, req PublishRequest) error {
	if p == nil {
		return errors.New("cluster: nil peer")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("cluster: encode publish: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/publish", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("cluster: create publish request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("cluster: publish to %s: %w", p.baseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("cluster: peer %s returned HTTP %d", p.baseURL, resp.StatusCode)
	}
	return nil
}

// SyncRoutes atomically replaces this peer's view of nodeID's subscriptions.
func (p *HTTPPeer) SyncRoutes(ctx context.Context, nodeID string, filters []string) error {
	if p == nil {
		return errors.New("cluster: nil peer")
	}
	if nodeID == "" {
		return errors.New("cluster: node ID is required")
	}
	body, err := json.Marshal(struct {
		Filters []string `json:"filters"`
	}{Filters: filters})
	if err != nil {
		return fmt.Errorf("cluster: encode route snapshot: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		p.baseURL+"/v1/routes/"+url.PathEscape(nodeID), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("cluster: create route request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("cluster: sync routes to %s: %w", p.baseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("cluster: peer %s returned HTTP %d for route snapshot", p.baseURL, resp.StatusCode)
	}
	return nil
}

// Fanout forwards one publication to the distinct target nodes. Every peer is
// attempted; returned errors identify all unavailable or rejecting nodes.
func Fanout(ctx context.Context, table *RouteTable, topic string, req PublishRequest, peers map[string]*HTTPPeer) error {
	if table == nil {
		return errors.New("cluster: route table is required")
	}
	if topic == "" || req.Topic != topic || req.MessageID == "" || req.QoS > 2 || !protocol.ValidatePublishTopic(topic) {
		return errors.New("cluster: invalid publish envelope")
	}
	var errs []error
	for _, nodeID := range table.NodesForTopic(topic) {
		peer := peers[nodeID]
		if peer == nil {
			errs = append(errs, fmt.Errorf("cluster: no peer configured for node %q", nodeID))
			continue
		}
		if err := peer.Publish(ctx, req); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ListenHTTPRPC starts an HTTP RPC server on a TCP address. The caller owns
// shutdown; this helper does not create unmanaged background goroutines.
func ListenHTTPRPC(addr string, server *HTTPRPCServer) (net.Listener, *http.Server, error) {
	if server == nil {
		return nil, nil, errors.New("cluster: RPC server is required")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("cluster: listen %s: %w", addr, err)
	}
	return ln, &http.Server{Handler: server.Handler(), ReadHeaderTimeout: 3 * time.Second}, nil
}

// SessionLease grants one node ownership of a client session. Generation
// fencing prevents an old node from mutating state after ownership changes.
type SessionLease struct {
	NodeID     string
	Generation uint64
	ExpiresAt  time.Time
}

type SessionOwnership struct {
	mu          sync.Mutex
	leases      map[string]SessionLease
	generations map[string]uint64
}

func NewSessionOwnership() *SessionOwnership {
	return &SessionOwnership{
		leases:      make(map[string]SessionLease),
		generations: make(map[string]uint64),
	}
}

func (o *SessionOwnership) Acquire(clientID, nodeID string, ttl time.Duration, now time.Time) (SessionLease, bool) {
	if o == nil || clientID == "" || nodeID == "" || ttl <= 0 {
		return SessionLease{}, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	current, exists := o.leases[clientID]
	if exists && current.ExpiresAt.After(now) && current.NodeID != nodeID {
		return SessionLease{}, false
	}
	generation := o.generations[clientID] + 1
	o.generations[clientID] = generation
	lease := SessionLease{NodeID: nodeID, Generation: generation, ExpiresAt: now.Add(ttl)}
	o.leases[clientID] = lease
	return lease, true
}

func (o *SessionOwnership) Renew(clientID string, lease SessionLease, ttl time.Duration, now time.Time) bool {
	if o == nil || clientID == "" || ttl <= 0 {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	current, exists := o.leases[clientID]
	if !exists || !current.ExpiresAt.After(now) ||
		current.Generation != lease.Generation || current.NodeID != lease.NodeID {
		return false
	}
	current.ExpiresAt = now.Add(ttl)
	o.leases[clientID] = current
	return true
}

func (o *SessionOwnership) Release(clientID string, lease SessionLease) bool {
	if o == nil || clientID == "" {
		return false
	}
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
	unique := nodes[:0]
	for _, nodeID := range nodes {
		if len(unique) == 0 || unique[len(unique)-1] != nodeID {
			unique = append(unique, nodeID)
		}
	}
	nodes = unique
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
