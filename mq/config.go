package mq

// Config 消息队列统一配置。
// 默认使用 outbox（数据库发件箱），可通过 Mode 切换为 rabbitmq / rocketmq / kafka，
// 业务代码只需使用统一的 Publish / PublishTx / Subscribe，无需改动投递方式。
type Config struct {
	Mode   string       `json:",default=outbox"`                     // outbox|rabbitmq|rocketmq|kafka
	Table  string       `json:",default=ga_workflow_message_outbox"` // outbox 表名
	Rabbit RabbitConfig `json:",optional"`                           // RabbitMQ 配置
	Rocket RocketConfig `json:",optional"`                           // RocketMQ 配置
	Kafka  KafkaConfig  `json:",optional"`                           // Kafka 配置
}

// KafkaConfig Kafka 连接与生产/消费配置（工作流 MQ 与设备采集 Kafka 直连共用）
type KafkaConfig struct {
	Brokers         []string `json:",optional"`                  // Broker 地址列表，如 ["127.0.0.1:9092"]
	Topic           string   `json:",default=workflow_events"`   // 主题
	GroupName       string   `json:",default=workflow_consumer"` // 消费组
	ClientId        string   `json:",optional"`                  // 客户端标识（日志/监控用）
	Username        string   `json:",optional"`                  // SASL 用户名
	Password        string   `json:",optional"`                  // SASL 密码
	SASLMechanism   string   `json:",optional"`                  // PLAIN | SCRAM-SHA-256 | SCRAM-SHA-512（空=无认证）
	WriteTimeoutSec int      `json:",default=10"`                // 生产写入超时（秒）
	ReadTimeoutSec  int      `json:",default=30"`                // 消费读取超时（秒）
	ProduceRetries  int      `json:",default=3"`                 // 生产失败重试次数（设备采集链路使用）
}

// RabbitConfig RabbitMQ 连接与投递配置
type RabbitConfig struct {
	URL              string `json:",optional"` // 完整 AMQP URL，填写后忽略 Host/Port 等
	Host             string `json:",default=127.0.0.1"`
	Port             int    `json:",default=5672"`
	Username         string `json:",default=guest"`
	Password         string `json:",default=guest"`
	VHost            string `json:",default=/"`
	Exchange         string `json:",default=workflow.events"`
	ExchangeType     string `json:",default=topic"`
	Queue            string `json:",default=workflow.consumer"`
	RoutingKeyPrefix string `json:",default=workflow."`
	Prefetch         int    `json:",default=50"`
}

// RocketConfig RocketMQ 连接与投递配置
type RocketConfig struct {
	NameServer []string `json:",optional"`
	GroupName  string   `json:",default=workflow_consumer"`
	Topic      string   `json:",default=workflow_events"`
	AccessKey  string   `json:",optional"`
	SecretKey  string   `json:",optional"`
	Retry      int      `json:",default=2"`
}

// OutboxConfig outbox 投递参数
type OutboxConfig struct {
	BatchSize    int64 `json:",default=100"`
	ScanInterval int64 `json:",default=5"` // 秒
	MaxRetry     int64 `json:",default=10"`
	LockTTL      int64 `json:",default=60"` // 秒
}

// Option 客户端可选参数
type Option func(*options)

type options struct {
	outbox         OutboxConfig
	handlerTimeout int64 // 毫秒
}

// WithOutbox 覆盖 outbox 投递参数（可复用业务侧已有配置）
func WithOutbox(cfg OutboxConfig) Option {
	return func(o *options) {
		if cfg.BatchSize > 0 {
			o.outbox.BatchSize = cfg.BatchSize
		}
		if cfg.ScanInterval > 0 {
			o.outbox.ScanInterval = cfg.ScanInterval
		}
		if cfg.MaxRetry > 0 {
			o.outbox.MaxRetry = cfg.MaxRetry
		}
		if cfg.LockTTL > 0 {
			o.outbox.LockTTL = cfg.LockTTL
		}
	}
}

// WithHandlerTimeout 设置本地订阅处理超时（毫秒）
func WithHandlerTimeout(milliseconds int64) Option {
	return func(o *options) {
		if milliseconds > 0 {
			o.handlerTimeout = milliseconds
		}
	}
}

func defaultOptions() options {
	return options{
		outbox: OutboxConfig{
			BatchSize:    100,
			ScanInterval: 5,
			MaxRetry:     10,
			LockTTL:      60,
		},
		handlerTimeout: 30000,
	}
}

func (c *Config) normalize() {
	if c.Mode == "" {
		c.Mode = ModeOutbox
	}
	if c.Table == "" {
		c.Table = "ga_workflow_message_outbox"
	}
	if c.Rabbit.Port == 0 {
		c.Rabbit.Port = 5672
	}
	if c.Rabbit.Username == "" {
		c.Rabbit.Username = "guest"
	}
	if c.Rabbit.Password == "" {
		c.Rabbit.Password = "guest"
	}
	if c.Rabbit.VHost == "" {
		c.Rabbit.VHost = "/"
	}
	if c.Rabbit.Exchange == "" {
		c.Rabbit.Exchange = "workflow.events"
	}
	if c.Rabbit.ExchangeType == "" {
		c.Rabbit.ExchangeType = "topic"
	}
	if c.Rabbit.Queue == "" {
		c.Rabbit.Queue = "workflow.consumer"
	}
	if c.Rabbit.Prefetch <= 0 {
		c.Rabbit.Prefetch = 50
	}
	if c.Rocket.GroupName == "" {
		c.Rocket.GroupName = "workflow_consumer"
	}
	if c.Rocket.Topic == "" {
		c.Rocket.Topic = "workflow_events"
	}
	if c.Kafka.Topic == "" {
		c.Kafka.Topic = "workflow_events"
	}
	if c.Kafka.GroupName == "" {
		c.Kafka.GroupName = "workflow_consumer"
	}
	if c.Kafka.WriteTimeoutSec <= 0 {
		c.Kafka.WriteTimeoutSec = 10
	}
	if c.Kafka.ReadTimeoutSec <= 0 {
		c.Kafka.ReadTimeoutSec = 30
	}
	if c.Kafka.ProduceRetries <= 0 {
		c.Kafka.ProduceRetries = 3
	}
}
