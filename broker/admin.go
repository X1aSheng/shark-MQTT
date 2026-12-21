package broker

// Read-only introspection used by the management API, plus the two explicit
// disconnect entry points an operator can call.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/X1aSheng/shark-mqtt/plugin"
	"github.com/X1aSheng/shark-mqtt/protocol"
	"github.com/X1aSheng/shark-mqtt/store"
)

type ClientInfo struct {
	ClientID string `json:"client_id"`
	Username string `json:"username,omitempty"`
	Online   bool   `json:"online"`
	// ProtocolVersion is the MQTT version byte: 3=3.1, 4=3.1.1, 5=5.0.
	ProtocolVersion uint8     `json:"protocol_version"`
	CleanStart      bool      `json:"clean_start"`
	KeepAlive       uint16    `json:"keep_alive"`
	ConnectedAt     time.Time `json:"connected_at"`
	LastActivity    time.Time `json:"last_activity"`
	// ExpiryInterval is the negotiated Session Expiry Interval: 0 means the
	// session ends with the connection.
	ExpiryInterval int `json:"session_expiry_interval"`
	// Subscriptions maps topic filter to granted QoS.
	Subscriptions map[string]uint8 `json:"subscriptions,omitempty"`
	// Inflight is the number of outbound QoS 1/2 messages awaiting acknowledgment.
	Inflight int `json:"inflight"`
}

func (b *Broker) Clients() []ClientInfo {
	b.mu.RLock()
	online := make(map[string]struct{}, len(b.connections))
	for id := range b.connections {
		online[id] = struct{}{}
	}
	b.mu.RUnlock()

	ids := b.sessions.ListSessions()
	out := make([]ClientInfo, 0, len(ids))
	for _, id := range ids {
		sess, ok := b.sessions.GetSession(id)
		if !ok {
			continue
		}
		info := b.clientInfo(sess)
		if _, isOnline := online[id]; isOnline {
			info.Online = true
		}
		out = append(out, info)
	}
	return out
}

func (b *Broker) Client(clientID string) (ClientInfo, bool) {
	sess, ok := b.sessions.GetSession(clientID)
	if !ok {
		return ClientInfo{}, false
	}
	info := b.clientInfo(sess)
	b.mu.RLock()
	_, info.Online = b.connections[clientID]
	b.mu.RUnlock()
	return info, true
}

func (b *Broker) clientInfo(sess *Session) ClientInfo {
	sess.mu.RLock()
	defer sess.mu.RUnlock()

	info := ClientInfo{
		ClientID:        sess.ClientID,
		Username:        sess.Username,
		ProtocolVersion: sess.ProtocolVer,
		CleanStart:      sess.IsClean,
		KeepAlive:       sess.KeepAlive,
		ConnectedAt:     sess.ConnectedAt,
		LastActivity:    sess.LastActivity,
		ExpiryInterval:  int(sess.ExpiryInterval),
		Inflight:        len(sess.Inflight) + len(sess.inboundQoS2),
	}
	if len(sess.Subscriptions) > 0 {
		info.Subscriptions = make(map[string]uint8, len(sess.Subscriptions))
		for filter, qos := range sess.Subscriptions {
			info.Subscriptions[filter] = qos
		}
	}
	return info
}

func (b *Broker) TopicStats() []TopicFilterStat {
	return b.topics.Stats()
}

func (b *Broker) DisconnectClient(clientID string) bool {
	b.mu.RLock()
	cs, ok := b.connections[clientID]
	b.mu.RUnlock()
	if !ok || cs == nil || cs.conn == nil {
		return false
	}

	// Suppress the will before closing: once the socket is down the readLoop
	// cannot tell an operator eviction from a client failure.
	b.will.RemoveWill(clientID)

	if err := cs.conn.Close(); err != nil {
		// The readLoop still wakes up and tears the session down; report only.
		b.logger.Debug("failed to close client connection on disconnect request",
			"clientID", clientID, "error", err)
	}
	return true
}

func (b *Broker) DisconnectAllClients() int {
	b.mu.RLock()
	ids := make([]string, 0, len(b.connections))
	for id := range b.connections {
		ids = append(ids, id)
	}
	b.mu.RUnlock()

	n := 0
	for _, id := range ids {
		if b.DisconnectClient(id) {
			n++
		}
	}
	return n
}

// Publish delivers an operator-authored MQTT PUBLISH through the normal broker
// routing path. It is primarily used by the management API and programmatic
// embedders that need an internal publish without opening a network connection.
func (b *Broker) Publish(ctx context.Context, topic string, payload []byte, qos uint8, retain bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !protocol.ValidatePublishTopic(topic) {
		return fmt.Errorf("invalid publish topic %q", topic)
	}
	if qos > 2 {
		return fmt.Errorf("invalid publish qos %d", qos)
	}

	if strings.HasPrefix(topic, "$SYS/") || topic == "$SYS" {
		return fmt.Errorf("management publish to system topic %q is not allowed", topic)
	}
	pkt := &protocol.PublishPacket{
		FixedHeader: protocol.FixedHeader{
			PacketType: protocol.PacketTypePublish,
			QoS:        qos,
			Retain:     retain,
		},
		Topic:   topic,
		Payload: append([]byte(nil), payload...),
	}
	if b.pluginMgr != nil {
		b.publishEvent(ctx, plugin.EventMessagePublished, plugin.EventData{
			Topic:   topic,
			Payload: pkt.Payload,
			QoS:     qos,
			Retain:  retain,
		}, plugin.OnMessage, &plugin.Context{
			Topic:   topic,
			Payload: pkt.Payload,
			QoS:     qos,
			Retain:  retain,
		})
	}
	b.metrics.IncMessagesPublished(qos)
	if retain {
		b.handleRetainedMessage(ctx, pkt)
	}
	for _, sub := range b.topics.Match(topic) {
		b.deliverToClient(ctx, sub.ClientID, "", pkt)
	}
	b.routeSharedPublish(ctx, "", pkt)
	return nil
}

// DeleteRetained removes a retained message by exact topic.
func (b *Broker) DeleteRetained(ctx context.Context, topic string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !protocol.ValidatePublishTopic(topic) {
		return false, fmt.Errorf("invalid retained topic %q", topic)
	}
	if b.retainedStore == nil {
		return false, nil
	}

	stripe := &b.retainedStripes[retainedStripeIndex(topic)]
	stripe.Lock()
	defer stripe.Unlock()

	existed := false
	if _, err := b.retainedStore.GetRetained(ctx, topic); err == nil {
		existed = true
	} else if !storeErrNotFound(err) {
		return false, err
	}
	if !existed {
		return false, nil
	}
	if err := b.retainedStore.DeleteRetained(ctx, topic); err != nil {
		return false, err
	}
	b.retainedCount.Add(-1)
	b.retainedMu.Lock()
	delete(b.retainedExpirations, topic)
	b.retainedMu.Unlock()
	b.metrics.SetRetainedMessages(int(b.retainedCount.Load()))
	return true, nil
}

func storeErrNotFound(err error) bool {
	return errors.Is(err, store.ErrRetainedNotFound)
}
