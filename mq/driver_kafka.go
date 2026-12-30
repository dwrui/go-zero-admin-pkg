package mq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"
	"github.com/zeromicro/go-zero/core/logx"
)

// ============================================================================
// Kafka 支持（设计约定）：
//   - 统一封装生产者/消费者，供工作流 MQ（Client）与设备采集链路直连复用；
//   - 生产端 acks=all、同步写入，写入成功即代表 Kafka 已持久化；
//   - 消费端手动提交位点：业务处理成功后才 CommitMessages，失败按退避重试，
//     进程重启/重平衡后未提交消息会重新投递（至少一次）；
//   - 可选 SASL PLAIN / SCRAM-SHA-256 / SCRAM-SHA-512 认证。
// ============================================================================

// KafkaRecord 单条 Kafka 消息（消费者回调入参）
type KafkaRecord struct {
	Topic     string
	Partition int
	Offset    int64
	Key       []byte
	Value     []byte
	Headers   map[string]string
	Time      time.Time
}

// KafkaHandler Kafka 消费处理函数；返回 error 时不会提交位点，按退避重试同一条消息
type KafkaHandler func(ctx context.Context, rec KafkaRecord) error

// normalizeKafkaConfig 填充默认值并校验必填项
func normalizeKafkaConfig(cfg KafkaConfig) (KafkaConfig, error) {
	if len(cfg.Brokers) == 0 {
		return cfg, errors.New("mq: kafka 模式需要配置 brokers")
	}
	brokers := make([]string, 0, len(cfg.Brokers))
	for _, b := range cfg.Brokers {
		b = strings.TrimSpace(b)
		if b != "" {
			brokers = append(brokers, b)
		}
	}
	if len(brokers) == 0 {
		return cfg, errors.New("mq: kafka brokers 不能为空")
	}
	cfg.Brokers = brokers
	if cfg.Topic == "" {
		return cfg, errors.New("mq: kafka topic 不能为空")
	}
	if cfg.GroupName == "" {
		return cfg, errors.New("mq: kafka 消费组不能为空")
	}
	if cfg.WriteTimeoutSec <= 0 {
		cfg.WriteTimeoutSec = 10
	}
	if cfg.ReadTimeoutSec <= 0 {
		cfg.ReadTimeoutSec = 30
	}
	if cfg.ProduceRetries <= 0 {
		cfg.ProduceRetries = 3
	}
	return cfg, nil
}

// buildKafkaSASL 构建 SASL 认证机制（用户名空 = 无认证）
func buildKafkaSASL(cfg KafkaConfig) (sasl.Mechanism, error) {
	if cfg.Username == "" {
		return nil, nil
	}
	switch strings.ToUpper(strings.TrimSpace(cfg.SASLMechanism)) {
	case "", "PLAIN":
		return plain.Auth{User: cfg.Username, Pass: cfg.Password}.AsMechanism(), nil
	case "SCRAM-SHA-256", "SCRAM-SHA256":
		return scram.Auth{User: cfg.Username, Pass: cfg.Password}.AsSha256Mechanism(), nil
	case "SCRAM-SHA-512", "SCRAM-SHA512":
		return scram.Auth{User: cfg.Username, Pass: cfg.Password}.AsSha512Mechanism(), nil
	default:
		return nil, fmt.Errorf("mq: 不支持的 kafka SASL 机制 %q（可选 PLAIN/SCRAM-SHA-256/SCRAM-SHA-512）", cfg.SASLMechanism)
	}
}

// KafkaProducer Kafka 同步生产者（acks=all，写入成功即已持久化）
type KafkaProducer struct {
	cfg    KafkaConfig
	topic  string
	cli    *kgo.Client
	mu     sync.Mutex
	closed bool
}

// NewKafkaProducer 创建 Kafka 生产者（不立即建连，首次写入时连接）
func NewKafkaProducer(cfg KafkaConfig) (*KafkaProducer, error) {
	cfg, err := normalizeKafkaConfig(cfg)
	if err != nil {
		return nil, err
	}
	mech, err := buildKafkaSASL(cfg)
	if err != nil {
		return nil, err
	}
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.Brokers...),
		kgo.ClientID(cfg.ClientId),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(time.Duration(cfg.WriteTimeoutSec) * time.Second),
	}
	if mech != nil {
		opts = append(opts, kgo.SASL(mech))
	}
	cli, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("mq: kafka create producer failed: %w", err)
	}
	return &KafkaProducer{cfg: cfg, topic: cfg.Topic, cli: cli}, nil
}

// Publish 同步写入一条消息；headers 可选（用于透传 replay 等标记）
func (p *KafkaProducer) Publish(ctx context.Context, key string, value []byte, headers map[string]string) error {
	if p == nil || p.cli == nil {
		return errors.New("mq: kafka producer 未初始化")
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("mq: kafka producer 已关闭")
	}
	p.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok && p.cfg.WriteTimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.cfg.WriteTimeoutSec)*time.Second)
		defer cancel()
	}
	hdrs := make([]kgo.RecordHeader, 0, len(headers))
	for k, v := range headers {
		hdrs = append(hdrs, kgo.RecordHeader{Key: k, Value: []byte(v)})
	}
	msg := &kgo.Record{
		Topic:   p.topic,
		Key:     []byte(key),
		Value:   value,
		Headers: hdrs,
	}
	if err := p.cli.ProduceSync(ctx, msg).FirstErr(); err != nil {
		return fmt.Errorf("kafka publish topic=%s failed: %w", p.topic, err)
	}
	return nil
}

// Close 关闭生产者
func (p *KafkaProducer) Close() error {
	if p == nil || p.cli == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	p.cli.Close()
	return nil
}

// KafkaConsumer Kafka 消费组消费者（手动提交位点）
type KafkaConsumer struct {
	cfg KafkaConfig
	cli *kgo.Client
}

// NewKafkaConsumer 创建 Kafka 消费者
func NewKafkaConsumer(cfg KafkaConfig) (*KafkaConsumer, error) {
	cfg, err := normalizeKafkaConfig(cfg)
	if err != nil {
		return nil, err
	}
	mech, err := buildKafkaSASL(cfg)
	if err != nil {
		return nil, err
	}
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.Brokers...),
		kgo.ClientID(cfg.ClientId),
		kgo.ConsumerGroup(cfg.GroupName),
		// 使用与旧版 kafka-go 一致的 range/roundrobin 协议，避免滚动升级/残留成员时出现 INCONSISTENT_GROUP_PROTOCOL
		kgo.Balancers(kgo.RangeBalancer(), kgo.RoundRobinBalancer()),
		kgo.ConsumeTopics(cfg.Topic),
		kgo.DisableAutoCommit(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(500 * time.Millisecond),
		kgo.FetchMaxBytes(10 << 20),
	}
	if mech != nil {
		opts = append(opts, kgo.SASL(mech))
	}
	cli, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("mq: kafka create consumer failed: %w", err)
	}
	return &KafkaConsumer{cfg: cfg, cli: cli}, nil
}

// Consume 阻塞消费：处理成功才提交位点；处理失败按退避重试同一条消息
func (c *KafkaConsumer) Consume(ctx context.Context, handler KafkaHandler) error {
	if c == nil || c.cli == nil {
		return errors.New("mq: kafka consumer 未初始化")
	}
	if handler == nil {
		return errors.New("mq: kafka handler 不能为空")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		fetches := c.cli.PollFetches(ctx)
		if errs := fetches.Errors(); len(errs) > 0 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for _, fe := range errs {
				if errors.Is(fe.Err, context.Canceled) || errors.Is(fe.Err, context.DeadlineExceeded) {
					continue
				}
				return fmt.Errorf("kafka fetch topic=%s partition=%d failed: %w", c.cfg.Topic, fe.Partition, fe.Err)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		var batch []*kgo.Record
		fetches.EachRecord(func(r *kgo.Record) {
			batch = append(batch, r)
		})
		if len(batch) == 0 {
			continue
		}
		for _, msg := range batch {
			rec := KafkaRecord{
				Topic:     msg.Topic,
				Partition: int(msg.Partition),
				Offset:    msg.Offset,
				Key:       msg.Key,
				Value:     msg.Value,
				Headers:   decodeKafkaHeaders(msg.Headers),
				Time:      msg.Timestamp,
			}
			if err := consumeWithRetry(ctx, handler, rec); err != nil {
				return err
			}
		}
		// 整批业务处理成功后才提交位点；失败时不提交，重启/重建消费者后重新消费
		if err := c.cli.CommitUncommittedOffsets(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// 提交失败：消息会被重新投递（至少一次），业务侧需幂等
			logx.Errorf("mq kafka commit failed topic=%s: %v", c.cfg.Topic, err)
		}
	}
}

// consumeWithRetry 处理失败退避重试同一条消息，直到成功或 ctx 取消
func consumeWithRetry(ctx context.Context, handler KafkaHandler, rec KafkaRecord) error {
	backoff := 200 * time.Millisecond
	for attempt := 1; ; attempt++ {
		err := handler(ctx, rec)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logx.Errorf("mq kafka consume topic=%s partition=%d offset=%d attempt=%d failed: %v",
			rec.Topic, rec.Partition, rec.Offset, attempt, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

// Close 关闭消费者
func (c *KafkaConsumer) Close() error {
	if c == nil || c.cli == nil {
		return nil
	}
	c.cli.Close()
	return nil
}

func decodeKafkaHeaders(headers []kgo.RecordHeader) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for _, h := range headers {
		out[h.Key] = string(h.Value)
	}
	return out
}

// ---- 工作流统一 MQ 客户端适配（broker 接口） ----

// kafkaEnvelope Kafka 中工作流事件封装（payload 原样 JSON）
type kafkaEnvelope struct {
	EventID     string          `json:"event_id"`
	EventType   string          `json:"event_type"`
	BizKey      string          `json:"biz_key,omitempty"`
	InstanceSeq int64           `json:"instance_seq,omitempty"`
	BusinessID  int64           `json:"business_id,omitempty"`
	OccurredAt  time.Time       `json:"occurred_at"`
	Payload     json.RawMessage `json:"payload"`
}

type kafkaBroker struct {
	cfg      KafkaConfig
	producer *KafkaProducer
	mu       sync.Mutex
	consumer *KafkaConsumer
}

func newKafkaBroker(cfg KafkaConfig) (*kafkaBroker, error) {
	cfg, err := normalizeKafkaConfig(cfg)
	if err != nil {
		return nil, err
	}
	producer, err := NewKafkaProducer(cfg)
	if err != nil {
		return nil, err
	}
	return &kafkaBroker{cfg: cfg, producer: producer}, nil
}

func (b *kafkaBroker) publish(ctx context.Context, msg Message) error {
	payload := msg.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	if !json.Valid(payload) {
		return fmt.Errorf("mq kafka: payload 必须是合法 JSON")
	}
	env := kafkaEnvelope{
		EventID:     msg.EventID,
		EventType:   msg.EventType,
		BizKey:      msg.BizKey,
		InstanceSeq: msg.InstanceSeq,
		BusinessID:  msg.BusinessID,
		OccurredAt:  msg.OccurredAt,
		Payload:     json.RawMessage(payload),
	}
	body, err := json.Marshal(env)
	if err != nil {
		return err
	}
	key := msg.BizKey
	if key == "" {
		key = msg.EventID
	}
	return b.producer.Publish(ctx, key, body, map[string]string{"event_type": msg.EventType})
}

func (b *kafkaBroker) subscribe(ctx context.Context, handler Handler) error {
	consumer, err := NewKafkaConsumer(b.cfg)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.consumer = consumer
	b.mu.Unlock()
	defer func() {
		_ = consumer.Close()
		b.mu.Lock()
		if b.consumer == consumer {
			b.consumer = nil
		}
		b.mu.Unlock()
	}()
	return consumer.Consume(ctx, func(ctx context.Context, rec KafkaRecord) error {
		var env kafkaEnvelope
		if err := json.Unmarshal(rec.Value, &env); err != nil {
			return fmt.Errorf("mq kafka decode envelope failed: %w", err)
		}
		msg := Message{
			EventID:     env.EventID,
			EventType:   env.EventType,
			BizKey:      env.BizKey,
			InstanceSeq: env.InstanceSeq,
			BusinessID:  env.BusinessID,
			OccurredAt:  env.OccurredAt,
			Payload:     []byte(env.Payload),
		}
		return handler(ctx, msg)
	})
}

func (b *kafkaBroker) close() error {
	var firstErr error
	if b.producer != nil {
		if err := b.producer.Close(); err != nil {
			firstErr = err
		}
	}
	b.mu.Lock()
	consumer := b.consumer
	b.mu.Unlock()
	if consumer != nil {
		if err := consumer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
