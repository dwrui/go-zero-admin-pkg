package mq

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/apache/rocketmq-client-go/v2"
	"github.com/apache/rocketmq-client-go/v2/consumer"
	"github.com/apache/rocketmq-client-go/v2/primitive"
	"github.com/apache/rocketmq-client-go/v2/producer"
	"github.com/zeromicro/go-zero/core/logx"
)

// rocketBroker RocketMQ 驱动，单 Topic + Tag（事件类型）模式
type rocketBroker struct {
	cfg      RocketConfig
	mu       sync.Mutex
	producer rocketmq.Producer
	started  bool
}

func newRocketBroker(cfg RocketConfig) (*rocketBroker, error) {
	if len(cfg.NameServer) == 0 {
		return nil, errRocketNameServer
	}
	return &rocketBroker{cfg: cfg}, nil
}

var errRocketNameServer = &rocketConfigError{"rocketmq 模式需要配置 NameServer"}

type rocketConfigError struct{ message string }

func (e *rocketConfigError) Error() string { return e.message }

func (b *rocketBroker) ensureProducer() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.started {
		return nil
	}
	options := []producer.Option{
		producer.WithNameServer(b.cfg.NameServer),
		producer.WithGroupName(b.cfg.GroupName + "_producer"),
		producer.WithRetry(b.cfg.Retry),
	}
	if b.cfg.AccessKey != "" {
		options = append(options, producer.WithCredentials(primitive.Credentials{
			AccessKey: b.cfg.AccessKey,
			SecretKey: b.cfg.SecretKey,
		}))
	}
	p, err := rocketmq.NewProducer(options...)
	if err != nil {
		return err
	}
	if err := p.Start(); err != nil {
		return err
	}
	b.producer = p
	b.started = true
	return nil
}

func (b *rocketBroker) publish(ctx context.Context, msg Message) error {
	if err := b.ensureProducer(); err != nil {
		return err
	}
	rocketMsg := primitive.NewMessage(b.cfg.Topic, msg.Payload)
	rocketMsg.WithTag(msg.EventType)
	rocketMsg.WithKeys([]string{msg.EventID})
	rocketMsg.WithProperty("event_id", msg.EventID)
	rocketMsg.WithProperty("event_type", msg.EventType)
	rocketMsg.WithProperty("biz_key", msg.BizKey)
	rocketMsg.WithProperty("instance_seq", strconv.FormatInt(msg.InstanceSeq, 10))
	rocketMsg.WithProperty("business_id", strconv.FormatInt(msg.BusinessID, 10))
	_, err := b.producer.SendSync(ctx, rocketMsg)
	return err
}

func (b *rocketBroker) subscribe(ctx context.Context, handler Handler) error {
	options := []consumer.Option{
		consumer.WithNameServer(b.cfg.NameServer),
		consumer.WithGroupName(b.cfg.GroupName),
		consumer.WithConsumerModel(consumer.Clustering),
	}
	if b.cfg.AccessKey != "" {
		options = append(options, consumer.WithCredentials(primitive.Credentials{
			AccessKey: b.cfg.AccessKey,
			SecretKey: b.cfg.SecretKey,
		}))
	}
	pushConsumer, err := rocketmq.NewPushConsumer(options...)
	if err != nil {
		return err
	}
	if err := pushConsumer.Subscribe(b.cfg.Topic, consumer.MessageSelector{}, func(ctx context.Context, messages ...*primitive.MessageExt) (consumer.ConsumeResult, error) {
		for _, message := range messages {
			msg := decodeRocketMessage(message)
			if err := handler(ctx, msg); err != nil {
				logx.Errorf("mq rocket consume %s failed: %v", msg.EventType, err)
				return consumer.ConsumeRetryLater, err
			}
		}
		return consumer.ConsumeSuccess, nil
	}); err != nil {
		return err
	}
	if err := pushConsumer.Start(); err != nil {
		return err
	}
	<-ctx.Done()
	if err := pushConsumer.Shutdown(); err != nil {
		logx.Errorf("mq rocket consumer shutdown failed: %v", err)
	}
	return nil
}

func decodeRocketMessage(message *primitive.MessageExt) Message {
	properties := message.GetProperties()
	eventID := properties["event_id"]
	if eventID == "" {
		eventID = message.MsgId
	}
	instanceSeq, _ := strconv.ParseInt(properties["instance_seq"], 10, 64)
	businessID, _ := strconv.ParseInt(properties["business_id"], 10, 64)
	occurredAt := time.Now()
	if message.BornTimestamp > 0 {
		occurredAt = time.Unix(0, message.BornTimestamp*int64(time.Millisecond))
	}
	return Message{
		EventID:     eventID,
		EventType:   message.GetTags(),
		BizKey:      properties["biz_key"],
		InstanceSeq: instanceSeq,
		BusinessID:  businessID,
		OccurredAt:  occurredAt,
		Payload:     message.Body,
	}
}

func (b *rocketBroker) close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.producer != nil {
		err := b.producer.Shutdown()
		b.producer = nil
		b.started = false
		return err
	}
	return nil
}
