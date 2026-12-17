package mq

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/zeromicro/go-zero/core/logx"
)

// rabbitBroker RabbitMQ 驱动，发布与消费使用独立连接
type rabbitBroker struct {
	cfg  RabbitConfig
	mu   sync.Mutex
	conn *amqp.Connection
	ch   *amqp.Channel
}

func newRabbitBroker(cfg RabbitConfig) *rabbitBroker {
	return &rabbitBroker{cfg: cfg}
}

func (b *rabbitBroker) url() string {
	if b.cfg.URL != "" {
		return b.cfg.URL
	}
	return fmt.Sprintf("amqp://%s:%s@%s:%d/%s",
		b.cfg.Username, b.cfg.Password, b.cfg.Host, b.cfg.Port, strings.TrimPrefix(b.cfg.VHost, "/"))
}

func (b *rabbitBroker) routingKey(eventType string) string {
	if strings.HasPrefix(eventType, b.cfg.RoutingKeyPrefix) {
		return eventType
	}
	return b.cfg.RoutingKeyPrefix + eventType
}

func (b *rabbitBroker) ensureChannel() (*amqp.Channel, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch != nil {
		return b.ch, nil
	}
	conn, err := amqp.Dial(b.url())
	if err != nil {
		return nil, fmt.Errorf("rabbitmq dial failed: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("rabbitmq channel failed: %w", err)
	}
	if err := ch.ExchangeDeclare(b.cfg.Exchange, b.cfg.ExchangeType, true, false, false, false, nil); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("rabbitmq exchange declare failed: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("rabbitmq confirm mode failed: %w", err)
	}
	b.conn, b.ch = conn, ch
	return ch, nil
}

func (b *rabbitBroker) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch != nil {
		_ = b.ch.Close()
		b.ch = nil
	}
	if b.conn != nil {
		_ = b.conn.Close()
		b.conn = nil
	}
}

func (b *rabbitBroker) publish(ctx context.Context, msg Message) error {
	ch, err := b.ensureChannel()
	if err != nil {
		return err
	}
	publishing := amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    msg.EventID,
		Timestamp:    time.Now(),
		Body:         msg.Payload,
		Headers: amqp.Table{
			"event_id":     msg.EventID,
			"event_type":   msg.EventType,
			"biz_key":      msg.BizKey,
			"instance_seq": msg.InstanceSeq,
			"business_id":  msg.BusinessID,
		},
	}
	confirmation, err := ch.PublishWithDeferredConfirmWithContext(
		ctx, b.cfg.Exchange, b.routingKey(msg.EventType), false, false, publishing)
	if err != nil {
		b.reset()
		return fmt.Errorf("rabbitmq publish failed: %w", err)
	}
	if confirmation != nil {
		confirmed, waitErr := confirmation.WaitContext(ctx)
		if waitErr != nil {
			b.reset()
			return fmt.Errorf("rabbitmq confirm wait failed: %w", waitErr)
		}
		if !confirmed {
			return fmt.Errorf("rabbitmq publish not confirmed")
		}
	}
	return nil
}

func (b *rabbitBroker) subscribe(ctx context.Context, handler Handler) error {
	conn, err := amqp.Dial(b.url())
	if err != nil {
		return fmt.Errorf("rabbitmq subscribe dial failed: %w", err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("rabbitmq subscribe channel failed: %w", err)
	}
	defer ch.Close()

	if err := ch.ExchangeDeclare(b.cfg.Exchange, b.cfg.ExchangeType, true, false, false, false, nil); err != nil {
		return fmt.Errorf("rabbitmq subscribe exchange declare failed: %w", err)
	}
	queue, err := ch.QueueDeclare(b.cfg.Queue, true, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("rabbitmq queue declare failed: %w", err)
	}
	bindingKey := b.cfg.RoutingKeyPrefix + "#"
	if b.cfg.RoutingKeyPrefix == "" {
		bindingKey = "#"
	}
	if err := ch.QueueBind(queue.Name, bindingKey, b.cfg.Exchange, false, nil); err != nil {
		return fmt.Errorf("rabbitmq queue bind failed: %w", err)
	}
	if err := ch.Qos(b.cfg.Prefetch, 0, false); err != nil {
		return fmt.Errorf("rabbitmq qos failed: %w", err)
	}
	deliveries, err := ch.Consume(queue.Name, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("rabbitmq consume failed: %w", err)
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = ch.Close()
		case <-done:
		}
	}()
	defer close(done)

	for delivery := range deliveries {
		msg := decodeRabbitMessage(delivery, b.cfg.RoutingKeyPrefix)
		if err := handler(ctx, msg); err != nil {
			logx.Errorf("mq rabbit consume %s failed: %v", msg.EventType, err)
			_ = delivery.Nack(false, true)
			continue
		}
		_ = delivery.Ack(false)
	}
	return nil
}

func decodeRabbitMessage(delivery amqp.Delivery, prefix string) Message {
	eventType := ""
	eventID := delivery.MessageId
	var businessID, instanceSeq int64
	if delivery.Headers != nil {
		eventType = headerString(delivery.Headers["event_type"])
		if eventID == "" {
			eventID = headerString(delivery.Headers["event_id"])
		}
		businessID = headerInt64(delivery.Headers["business_id"])
		instanceSeq = headerInt64(delivery.Headers["instance_seq"])
	}
	if eventType == "" {
		eventType = strings.TrimPrefix(delivery.RoutingKey, prefix)
	}
	return Message{
		EventID:     eventID,
		EventType:   eventType,
		BizKey:      headerString(delivery.Headers["biz_key"]),
		InstanceSeq: instanceSeq,
		BusinessID:  businessID,
		OccurredAt:  delivery.Timestamp,
		Payload:     delivery.Body,
	}
}

func headerString(value interface{}) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	default:
		return ""
	}
}

func headerInt64(value interface{}) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int32:
		return int64(typed)
	case int:
		return int64(typed)
	case float64:
		return int64(typed)
	case string:
		parsed, _ := strconv.ParseInt(typed, 10, 64)
		return parsed
	case []byte:
		parsed, _ := strconv.ParseInt(string(typed), 10, 64)
		return parsed
	default:
		return 0
	}
}

func (b *rabbitBroker) close() error {
	b.reset()
	return nil
}
