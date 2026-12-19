//go:build store_badger

package badger

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/X1aSheng/shark-mqtt/protocol"
	"github.com/X1aSheng/shark-mqtt/store"
	"github.com/dgraph-io/badger/v4"
)

// Ensure interface compliance.
var _ store.RetainedStore = (*RetainedStore)(nil)

// RetainedStore implements store.RetainedStore using BadgerDB.
type RetainedStore struct {
	db        *badger.DB
	keyPrefix string
}

// RetainedStoreConfig holds configuration for Badger retained store.
type RetainedStoreConfig struct {
	DB        *badger.DB
	KeyPrefix string
}

// NewRetainedStore creates a new BadgerDB-backed retained message store.
func NewRetainedStore(cfg RetainedStoreConfig) *RetainedStore {
	prefix := cfg.KeyPrefix
	if prefix == "" {
		prefix = "mqtt:retained:"
	}
	return &RetainedStore{
		db:        cfg.DB,
		keyPrefix: prefix,
	}
}

func (s *RetainedStore) topicKey(topic string) []byte {
	return []byte(s.keyPrefix + topic)
}

func (s *RetainedStore) SaveRetained(ctx context.Context, msg *store.RetainedMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if msg == nil {
		return fmt.Errorf("store: cannot save nil retained message")
	}
	// Per MQTT spec, a retained message with zero-length payload deletes the existing retained message.
	if len(msg.Payload) == 0 {
		return s.DeleteRetained(ctx, msg.Topic)
	}
	retained := *msg
	if retained.Timestamp.IsZero() {
		// persist the store time so retained TTLs survive restarts (audit)
		retained.Timestamp = time.Now()
	}
	serialized, err := json.Marshal(&retained)
	if err != nil {
		return fmt.Errorf("serialize retained: %w", err)
	}
	return s.db.Update(func(txn *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return txn.Set(s.topicKey(msg.Topic), serialized)
	})
}

func (s *RetainedStore) GetRetained(ctx context.Context, topic string) (*store.RetainedMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var retained store.RetainedMessage
	err := s.db.View(func(txn *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		item, err := txn.Get(s.topicKey(topic))
		if err != nil {
			if err == badger.ErrKeyNotFound {
				return store.ErrRetainedNotFound
			}
			return fmt.Errorf("get retained: %w", err)
		}
		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, &retained)
		})
	})
	if err != nil {
		return nil, err
	}
	return &retained, nil
}

func (s *RetainedStore) DeleteRetained(ctx context.Context, topic string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.db.Update(func(txn *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := txn.Delete(s.topicKey(topic))
		if err == badger.ErrKeyNotFound {
			return nil
		}
		return err
	})
}

func (s *RetainedStore) MatchRetained(ctx context.Context, pattern string) ([]*store.RetainedMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var messages []*store.RetainedMessage
	err := s.db.View(func(txn *badger.Txn) error {
		// Values are fetched individually below, so skip the iterator's value
		// prefetch to avoid allocating every entry during a full scan (NEW-13).
		itOpts := badger.DefaultIteratorOptions
		itOpts.PrefetchValues = false
		it := txn.NewIterator(itOpts)
		defer it.Close()

		prefix := []byte(s.keyPrefix)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			item := it.Item()
			key := string(item.Key())
			topic := strings.TrimPrefix(key, s.keyPrefix)

			if protocol.MatchTopic(pattern, topic) {
				val, err := item.ValueCopy(nil)
				if err != nil {
					return fmt.Errorf("read retained message %q: %w", topic, err)
				}
				var msg store.RetainedMessage
				if err := json.Unmarshal(val, &msg); err != nil {
					return fmt.Errorf("deserialize retained message %q: %w", topic, err)
				}
				messages = append(messages, &msg)
			}
		}
		return nil
	})
	return messages, err
}
