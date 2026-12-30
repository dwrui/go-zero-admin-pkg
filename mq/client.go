package mq

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/dwrui/go-zero-admin-pkg/utils/db"
	"github.com/zeromicro/go-zero/core/breaker"
	"github.com/zeromicro/go-zero/core/logx"
)

// broker 真实消息中间件抽象，outbox 模式为 nil
type broker interface {
	publish(ctx context.Context, msg Message) error
	subscribe(ctx context.Context, handler Handler) error
	close() error
}

type client struct {
	cfg      Config
	store    *store
	opts     options
	broker   broker
	brk      breaker.Breaker
	worker   string
	mu       sync.RWMutex
	handlers map[string][]Handler
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	started  bool
}

// New 创建统一消息客户端
func New(cfg Config, database *db.DBManager, opts ...Option) (Client, error) {
	cfg.normalize()
	options := defaultOptions()
	for _, opt := range opts {
		opt(&options)
	}
	st, err := newStore(database, cfg.Table)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	c := &client{
		cfg:      cfg,
		store:    st,
		opts:     options,
		worker:   fmt.Sprintf("%s:%d", host, os.Getpid()),
		brk:      breaker.NewBreaker(),
		handlers: make(map[string][]Handler),
	}
	switch cfg.Mode {
	case ModeOutbox:
	case ModeRabbitMQ:
		c.broker = newRabbitBroker(cfg.Rabbit)
	case ModeRocketMQ:
		b, err := newRocketBroker(cfg.Rocket)
		if err != nil {
			return nil, err
		}
		c.broker = b
	case ModeKafka:
		b, err := newKafkaBroker(cfg.Kafka)
		if err != nil {
			return nil, err
		}
		c.broker = b
	default:
		return nil, fmt.Errorf("mq: 不支持的模式 %q，可选 outbox/rabbitmq/rocketmq/kafka", cfg.Mode)
	}
	return c, nil
}

// MustNew 创建失败直接 panic，便于服务启动时快速失败
func MustNew(cfg Config, database *db.DBManager, opts ...Option) Client {
	c, err := New(cfg, database, opts...)
	if err != nil {
		panic(err)
	}
	return c
}

func (c *client) Mode() string { return c.cfg.Mode }

func (c *client) Publish(ctx context.Context, msg Message) error {
	return c.store.insert(ctx, nil, msg)
}

func (c *client) PublishTx(ctx context.Context, session *db.Session, msg Message) error {
	if session == nil {
		return c.Publish(ctx, msg)
	}
	return c.store.insert(ctx, session, msg)
}

func (c *client) Subscribe(eventTypes []string, handler Handler) {
	if handler == nil {
		return
	}
	if len(eventTypes) == 0 {
		eventTypes = []string{"*"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, eventType := range eventTypes {
		c.handlers[eventType] = append(c.handlers[eventType], handler)
	}
}

func (c *client) handlersFor(eventType string) []Handler {
	c.mu.RLock()
	defer c.mu.RUnlock()
	list := make([]Handler, 0, len(c.handlers[eventType])+len(c.handlers["*"]))
	list = append(list, c.handlers[eventType]...)
	list = append(list, c.handlers["*"]...)
	return list
}

func (c *client) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return nil
	}
	c.started = true
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.mu.Unlock()

	if c.broker != nil {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			c.consumeLoop(runCtx)
		}()
	}

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.loop(runCtx)
	}()
	return nil
}

func (c *client) Close() error {
	c.mu.Lock()
	cancel := c.cancel
	c.cancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
	if c.broker != nil {
		return c.broker.close()
	}
	return nil
}

// consumeLoop 启动 MQ 消费者，失败时退避重连
func (c *client) consumeLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if err := c.broker.subscribe(ctx, c.handleMessage); err != nil {
			logx.Errorf("mq consume subscribe failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-timeAfter(5):
		}
	}
}

// handleMessage 统一消费入口，未注册的事件类型直接忽略
func (c *client) handleMessage(ctx context.Context, msg Message) error {
	handlers := c.handlersFor(msg.EventType)
	if len(handlers) == 0 {
		logx.Infof("mq event %s ignored", msg.EventType)
		return nil
	}
	for _, handler := range handlers {
		callCtx, cancel := context.WithTimeout(ctx, durationMillis(c.opts.handlerTimeout))
		err := handler(callCtx, msg)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}
