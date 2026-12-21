# Cluster MVP Design and Delivery Status

## Status

The `cluster` package currently provides concurrency-safe in-process primitives
for static membership, subscription-to-node routes, session leases, shared
subscription selection, and authenticated HTTP publish/route-snapshot RPC.

**This is not a deployable clustered broker yet.** The broker does not currently
announce local subscriptions to peers, consume remote route updates, forward
regular MQTT publishes, or persist leases across node failure. Do not increase
Kubernetes replicas or enable HPA on the assumption that nodes coordinate.

## First supported topology

The first production target is a small, static three-node cluster. Membership
is configured explicitly (or supplied by a Kubernetes discovery adapter), and
MQTT client connections remain sticky to one node. Sessions are not migrated
while connected. After node loss, clients reconnect and restore persisted
sessions on a surviving node.

The initial release must not claim zero-loss failover. QoS inflight state,
retained messages, wills, and session ownership must each have an explicit
durability and recovery contract before the topology is production-ready.

## Components and contracts

1. **Membership:** `Discovery` returns stable node IDs and RPC addresses.
   Production discovery must provide health/lease expiry; `StaticDiscovery`
   alone is appropriate only for fixed deployments and tests.
2. **Subscription routing:** `RouteTable` stores filter-to-node membership.
   Adds/removes must be idempotent and replayable after a node restart. A topic
   publish is sent once to each remote node with at least one matching local
   subscription; the receiving broker performs its usual local fan-out.
3. **Peer RPC:** `HTTPRPCServer` accepts bounded JSON publish envelopes and
   atomic per-node route snapshots, and requires a 256-bit-or-longer bearer
   token. Deploy it only on a private cluster listener protected by TLS or
   equivalent network policy. `HTTPPeer` rejects cleartext non-loopback
   addresses. Health
   checks are intentionally unauthenticated and must not expose node details.
4. **Session ownership:** a lease is identified by `(clientID, nodeID,
   generation)`; every state mutation must reject stale generations. The
   current `SessionOwnership` map is process-local and is only a unit-test
   primitive. A shared, durable compare-and-swap lease store or consensus
   service is required before it can arbitrate real nodes.
5. **Shared subscriptions:** `SharedRouter` is a deterministic scheduler
   primitive. Cluster-wide membership, availability, retry semantics, and
   exactly-once group selection still require integration and failure tests.

## Required implementation order

1. Define a versioned cluster configuration with unique node ID, private RPC
   address, peer authentication secret, and bounded timeouts. Reject duplicate
   node IDs, self-address mismatches, and public cleartext endpoints.
2. Implement subscription add/remove RPC and periodic full route snapshots.
   Route updates must be idempotent, versioned, and recover after missed
   updates or peer restart.
3. Integrate broker SUBSCRIBE/UNSUBSCRIBE with route updates. Update local
   routes only after the local session operation succeeds; report remote route
   failures and retry them without blocking MQTT packet-processing goroutines.
4. Integrate publish forwarding after local validation/authorization and before
   successful QoS acknowledgement. Preserve message identity and properties.
   Add bounded deduplication by `(originNodeID, messageID)` to prevent forwarding
   loops and retries from duplicating delivery.
5. Persist leases with fencing tokens and define node-loss detection. On
   takeover, reject writes from stale owners; do not infer ownership from a
   Redis session snapshot alone.
6. Make retained-store and offline-message semantics explicit across nodes.
   Test will scheduling through node loss and ensure graceful shutdown does not
   emit a cluster-wide will storm.
7. Integrate global shared-subscription selection and prove one group member
   receives each message under peer failure and concurrent membership changes.
8. Add three-node fault-injection tests, rolling upgrade tests, network
   partition tests, and an operator runbook before enabling multi-replica
   deployment templates.

## Acceptance criteria

- A remote subscription routes matching messages to the owning node, and
  unrelated nodes receive none.
- Duplicate route updates and repeated RPC requests are idempotent.
- Invalid tokens, malformed envelopes, oversized bodies, unknown peers, and
  stale ownership generations fail closed.
- A node restart reconstructs route state from a full snapshot.
- A node failure causes bounded reconnect and session recovery without
  duplicate shared-subscription delivery.
- Tests cover delayed, duplicated, reordered, and lost peer requests.
- The deployment guide explicitly warns that horizontal scaling is unsupported
  until the complete acceptance suite passes.
