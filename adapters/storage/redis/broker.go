// Package redis implements storage.EventBroker, storage.ControlChannel, and
// a hot worker/session routing registry backed by Redis or Valkey.
package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/afterlune/lune/core/storage"
	goredis "github.com/redis/go-redis/v9"
)

const (
	defaultPrefix            = "lune"
	defaultLiveBufferSize    = 64
	defaultControlBufferSize = 32
)

// Config configures a Redis/Valkey Broker or WorkerRegistry.
type Config struct {
	Client            goredis.UniversalClient
	Addr              string
	Password          string
	DB                int
	Prefix            string
	LiveBufferSize    int
	ControlBufferSize int
}

func (c Config) normalized() Config {
	if c.Prefix == "" {
		c.Prefix = defaultPrefix
	}
	if c.LiveBufferSize <= 0 {
		c.LiveBufferSize = defaultLiveBufferSize
	}
	if c.ControlBufferSize <= 0 {
		c.ControlBufferSize = defaultControlBufferSize
	}
	return c
}

func openClient(cfg Config) (goredis.UniversalClient, bool, error) {
	if cfg.Client != nil {
		return cfg.Client, false, nil
	}
	if cfg.Addr == "" {
		return nil, false, errors.New("redis client or addr is required")
	}
	client := goredis.NewClient(&goredis.Options{
		Addr:     cfg.Addr,
		Password: cfg.Password,
		DB:       cfg.DB,
	})
	return client, true, nil
}

type eventEnvelope struct {
	Kind    string          `json:"k"`
	Payload json.RawMessage `json:"p,omitempty"`
}

const (
	envelopeLive    = "live"
	envelopeDurable = "durable"
)

// Broker distributes transient live payloads, durable event wakeups, and
// runtime control signals over Redis/Valkey Pub/Sub.
type Broker struct {
	client            goredis.UniversalClient
	ownClient         bool
	prefix            string
	liveBufferSize    int
	controlBufferSize int

	mu     sync.Mutex
	closed bool
	nextID uint64
	subs   map[uint64]func()
}

var (
	_ storage.EventBroker    = (*Broker)(nil)
	_ storage.ControlChannel = (*Broker)(nil)
)

// New constructs a Redis/Valkey Broker implementing EventBroker and ControlChannel.
func New(cfg Config) (*Broker, error) {
	cfg = cfg.normalized()
	client, ownClient, err := openClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Broker{
		client:            client,
		ownClient:         ownClient,
		prefix:            cfg.Prefix,
		liveBufferSize:    cfg.LiveBufferSize,
		controlBufferSize: cfg.ControlBufferSize,
		subs:              make(map[uint64]func()),
	}, nil
}

func (b *Broker) eventChannel(sessionID string) string {
	return b.prefix + ":events:" + sessionID
}

func (b *Broker) controlChannel() string {
	return b.prefix + ":control"
}

func (b *Broker) registerSub(closeFn func()) (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, errors.New("redis broker is closed")
	}
	b.nextID++
	id := b.nextID
	b.subs[id] = closeFn
	return id, nil
}

func (b *Broker) unregisterSub(id uint64) {
	b.mu.Lock()
	delete(b.subs, id)
	b.mu.Unlock()
}

// PublishLive broadcasts one transient stream payload to session subscribers.
func (b *Broker) PublishLive(ctx context.Context, sessionID string, payload json.RawMessage) error {
	if b == nil || b.client == nil || sessionID == "" {
		return errors.New("redis broker and session id are required")
	}
	if !json.Valid(payload) {
		return errors.New("live event payload must be valid JSON")
	}
	raw, err := json.Marshal(eventEnvelope{
		Kind:    envelopeLive,
		Payload: append(json.RawMessage(nil), payload...),
	})
	if err != nil {
		return err
	}
	return b.client.Publish(ctx, b.eventChannel(sessionID), raw).Err()
}

// NotifyDurable broadcasts a wakeup signal indicating new durable events exist.
func (b *Broker) NotifyDurable(ctx context.Context, sessionID string) error {
	if b == nil || b.client == nil || sessionID == "" {
		return errors.New("redis broker and session id are required")
	}
	raw, err := json.Marshal(eventEnvelope{Kind: envelopeDurable})
	if err != nil {
		return err
	}
	return b.client.Publish(ctx, b.eventChannel(sessionID), raw).Err()
}

type brokerSubscription struct {
	live    chan json.RawMessage
	changed chan struct{}
	closeFn func() error
	once    sync.Once
}

func (s *brokerSubscription) Live() <-chan json.RawMessage { return s.live }
func (s *brokerSubscription) Changed() <-chan struct{}     { return s.changed }
func (s *brokerSubscription) Close() error {
	var err error
	s.once.Do(func() {
		if s.closeFn != nil {
			err = s.closeFn()
		}
	})
	return err
}

// Subscribe listens for transient live payloads and durable event wakeups for one session.
func (b *Broker) Subscribe(ctx context.Context, sessionID string) (storage.EventSubscription, error) {
	if b == nil || b.client == nil || ctx == nil || sessionID == "" {
		return nil, errors.New("redis broker, context, and session id are required")
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return nil, errors.New("redis broker is closed")
	}

	channel := b.eventChannel(sessionID)
	pubsub := b.client.Subscribe(ctx, channel)
	if _, err := pubsub.Receive(ctx); err != nil {
		_ = pubsub.Close()
		return nil, fmt.Errorf("subscribe redis event channel %q: %w", channel, err)
	}

	liveCh := make(chan json.RawMessage, b.liveBufferSize)
	changedCh := make(chan struct{}, 1)
	done := make(chan struct{})

	var closeOnce sync.Once
	var subID uint64
	stop := func() {
		closeOnce.Do(func() {
			b.unregisterSub(subID)
			_ = pubsub.Close()
			<-done
		})
	}

	id, err := b.registerSub(stop)
	if err != nil {
		_ = pubsub.Close()
		return nil, err
	}
	subID = id

	go func() {
		defer close(done)
		defer close(liveCh)
		defer close(changedCh)
		msgCh := pubsub.Channel()
		for msg := range msgCh {
			if msg == nil {
				continue
			}
			var env eventEnvelope
			if err := json.Unmarshal([]byte(msg.Payload), &env); err != nil {
				continue
			}
			switch env.Kind {
			case envelopeLive:
				if len(env.Payload) == 0 {
					continue
				}
				select {
				case liveCh <- append(json.RawMessage(nil), env.Payload...):
				default:
				}
			case envelopeDurable:
				select {
				case changedCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	return &brokerSubscription{
		live:    liveCh,
		changed: changedCh,
		closeFn: func() error {
			stop()
			return nil
		},
	}, nil
}

// PublishControl broadcasts an out-of-band execution control signal.
func (b *Broker) PublishControl(ctx context.Context, signal storage.ControlSignal) error {
	if b == nil || b.client == nil || ctx == nil {
		return errors.New("redis broker and context are required")
	}
	if signal.Kind == "" || signal.SessionID == "" {
		return errors.New("control signal kind and session id are required")
	}
	raw, err := json.Marshal(signal)
	if err != nil {
		return err
	}
	return b.client.Publish(ctx, b.controlChannel(), raw).Err()
}

// SubscribeControl listens for cross-instance runtime control signals.
func (b *Broker) SubscribeControl(ctx context.Context) (<-chan storage.ControlSignal, func(), error) {
	if b == nil || b.client == nil || ctx == nil {
		return nil, nil, errors.New("redis broker and context are required")
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return nil, nil, errors.New("redis broker is closed")
	}

	channel := b.controlChannel()
	pubsub := b.client.Subscribe(ctx, channel)
	if _, err := pubsub.Receive(ctx); err != nil {
		_ = pubsub.Close()
		return nil, nil, fmt.Errorf("subscribe redis control channel %q: %w", channel, err)
	}

	out := make(chan storage.ControlSignal, b.controlBufferSize)
	done := make(chan struct{})

	var closeOnce sync.Once
	var subID uint64
	stop := func() {
		closeOnce.Do(func() {
			b.unregisterSub(subID)
			_ = pubsub.Close()
			<-done
		})
	}

	id, err := b.registerSub(stop)
	if err != nil {
		_ = pubsub.Close()
		return nil, nil, err
	}
	subID = id

	go func() {
		defer close(done)
		defer close(out)
		msgCh := pubsub.Channel()
		for msg := range msgCh {
			if msg == nil {
				continue
			}
			var sig storage.ControlSignal
			if err := json.Unmarshal([]byte(msg.Payload), &sig); err != nil {
				continue
			}
			out <- sig
		}
	}()

	return out, stop, nil
}

// Close closes active subscriptions and the underlying Redis client if owned.
func (b *Broker) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	closeFns := make([]func(), 0, len(b.subs))
	for _, fn := range b.subs {
		closeFns = append(closeFns, fn)
	}
	b.subs = make(map[uint64]func())
	b.mu.Unlock()

	for _, fn := range closeFns {
		fn()
	}
	if b.ownClient && b.client != nil {
		return b.client.Close()
	}
	return nil
}
