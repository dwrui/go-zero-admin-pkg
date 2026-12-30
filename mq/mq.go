package mq

import (
	"context"
	"time"

	"github.com/dwrui/go-zero-admin-pkg/utils/db"
)

// 投递模式
const (
	ModeOutbox   = "outbox"
	ModeRabbitMQ = "rabbitmq"
	ModeRocketMQ = "rocketmq"
	ModeKafka    = "kafka"
)

// Message 统一消息体
type Message struct {
	EventID     string    // 事件唯一 ID，为空时自动生成
	EventType   string    // 事件类型，如 workflow.instance.completed
	BizKey      string    // 业务键，用于分区/去重，如 instanceId:seq
	InstanceSeq int64     // 实例状态版本
	BusinessID  int64     // 租户/业务主账号 ID
	OccurredAt  time.Time // 事件发生时间
	Payload     []byte    // 消息体 JSON
}

// Handler 消息处理器
type Handler func(ctx context.Context, msg Message) error

// Client 统一消息客户端。
// outbox 模式：消息落库后由内置 Dispatcher 投递到本地订阅者；
// rabbitmq/rocketmq 模式：消息同样先落 outbox，再由 Dispatcher 转发到 MQ，订阅者从 MQ 消费。
type Client interface {
	Mode() string
	// Publish 非事务发布
	Publish(ctx context.Context, msg Message) error
	// PublishTx 事务内发布，保证业务数据与消息同事务
	PublishTx(ctx context.Context, session *db.Session, msg Message) error
	// Subscribe 注册处理器；eventTypes 为空或包含 "*" 表示订阅全部
	Subscribe(eventTypes []string, handler Handler)
	// Start 启动投递器与消费者
	Start(ctx context.Context) error
	// Close 停止并释放连接
	Close() error
}
