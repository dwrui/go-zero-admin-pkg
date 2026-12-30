// Package notify 服务端告警通知（P2 监控）：钉钉/企业微信机器人 + SMTP 邮件。
//
// 设计要点：
//   - 只放服务端：告警判定事实来源（阈值引擎/离线告警/心跳阈值/DLQ）都在服务端，凭据不落到现场边缘设备；
//   - 异步有界队列 + 同 key 冷却去重 + 失败重试，绝不阻塞采集/MQTT 回调；
//   - 基础设施级告警（进程挂、CPU/内存、MySQL/Redis 异常）交给 Prometheus/Grafana 告警规则，
//     本包只承担业务侧告警通知。
package notify

import (
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/zeromicro/go-zero/core/logx"
)

// 级别（数值越大越严重）
const (
	LevelInfo     = "info"
	LevelWarn     = "warn"
	LevelCritical = "critical"
)

// Event 一条待发送的告警事件
type Event struct {
	Key      string    // 去重 key（如 alarm:12:3 / offline:12 / edge:GW001:dlq_count），相同 key 在冷却窗口内只发一次
	Source   string    // 来源：threshold|offline|edge_heartbeat|server_dlq|control
	Level    string    // info|warn|critical（空默认 warn）
	Title    string    // 标题
	Content  string    // 正文（支持 markdown）
	DeviceID int64     `json:",optional"`
	PointID  int64     `json:",optional"`
	Gateway  string    `json:",optional"`
	Time     time.Time `json:",optional"`
}

// ChannelConfig 单个通知渠道配置
type ChannelConfig struct {
	Type      string   `json:"type"` // dingtalk | wecom | email
	Enabled   bool     `json:"enabled,optional"`
	MinLevel  string   `json:"minLevel,optional"` // info|warn|critical，默认 warn
	Webhook   string   `json:"webhook,optional"`
	Secret    string   `json:"secret,optional"`    // 钉钉加签密钥（SEC 开头）
	AtMobiles []string `json:"atMobiles,optional"` // 钉钉 @手机号
	// 邮件（type=email）
	SMTPHost string   `json:"smtpHost,optional"` // host:port，如 smtp.example.com:587
	Username string   `json:"username,optional"`
	Password string   `json:"password,optional"`
	From     string   `json:"from,optional"`
	To       []string `json:"to,optional"`
	UseTLS   bool     `json:"useTLS,optional"` // true=465 隐式 TLS；false=明文/STARTTLS
}

// Config 通知模块配置（device.yaml 的 notify 段）
type Config struct {
	Enabled     bool            `json:",optional"`
	CooldownSec int             `json:",optional"` // 同 key 冷却秒（默认 300）
	QueueSize   int             `json:",optional"` // 异步队列长度（默认 1024）
	TimeoutSec  int             `json:",optional"` // 单次发送超时秒（默认 5）
	Channels    []ChannelConfig `json:",optional"`
}

var (
	notifySentTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "device", Subsystem: "notify", Name: "sent_total",
		Help: "告警通知发送成功数（channel/level）",
	}, []string{"channel", "level"})

	notifyFailedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "device", Subsystem: "notify", Name: "failed_total",
		Help: "告警通知发送失败数（channel/level）",
	}, []string{"channel", "level"})

	notifyDroppedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "device", Subsystem: "notify", Name: "dropped_total",
		Help: "告警通知丢弃数（reason=queue_full|cooldown）",
	}, []string{"reason"})
)

// Sender 渠道发送接口
type Sender interface {
	Name() string
	MinLevel() int
	Send(ev *Event, timeout time.Duration) error
}

// Dispatcher 异步通知分发器
type Dispatcher struct {
	cfg      Config
	senders  []Sender
	ch       chan Event
	mu       sync.Mutex
	lastSent map[string]time.Time
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

var (
	defaultMu sync.RWMutex
	defaultD  *Dispatcher
)

// SetDefault 设置全局默认分发器（svc 启动时调用）；d 为 nil 表示关闭通知
func SetDefault(d *Dispatcher) {
	defaultMu.Lock()
	defaultD = d
	defaultMu.Unlock()
}

// Default 返回全局默认分发器（可能为 nil）
func Default() *Dispatcher {
	defaultMu.RLock()
	d := defaultD
	defaultMu.RUnlock()
	return d
}

// Send 向全局默认分发器投递事件（nil/未启用时静默忽略，永不阻塞）
func Send(ev Event) {
	if d := Default(); d != nil {
		d.Send(ev)
	}
}

// New 按配置创建分发器；未启用或没有可用渠道时返回 nil
func New(cfg Config) *Dispatcher {
	if !cfg.Enabled {
		return nil
	}
	var senders []Sender
	for _, cc := range cfg.Channels {
		if !cc.Enabled {
			continue
		}
		var s Sender
		var err error
		switch cc.Type {
		case "dingtalk":
			s, err = newDingTalkSender(cc)
		case "wecom":
			s, err = newWeComSender(cc)
		case "email":
			s, err = newEmailSender(cc)
		default:
			err = fmt.Errorf("unknown notify channel type %q", cc.Type)
		}
		if err != nil {
			logx.Errorf("notify channel %s init failed: %v", cc.Type, err)
			continue
		}
		senders = append(senders, s)
	}
	if len(senders) == 0 {
		logx.Errorf("notify enabled but no valid channel configured, notification disabled")
		return nil
	}
	if cfg.CooldownSec <= 0 {
		cfg.CooldownSec = 300
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 1024
	}
	if cfg.TimeoutSec <= 0 {
		cfg.TimeoutSec = 5
	}
	d := &Dispatcher{
		cfg:      cfg,
		senders:  senders,
		ch:       make(chan Event, cfg.QueueSize),
		lastSent: make(map[string]time.Time),
		stopCh:   make(chan struct{}),
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.loop()
	}()
	logx.Infof("notify dispatcher started: channels=%d cooldown=%ds queue=%d", len(senders), cfg.CooldownSec, cfg.QueueSize)
	return d
}

// Send 非阻塞投递（队列满丢弃并计数，避免拖慢采集/消费链路）
func (d *Dispatcher) Send(ev Event) {
	if d == nil {
		return
	}
	if ev.Level == "" {
		ev.Level = LevelWarn
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	if ev.Key != "" {
		d.mu.Lock()
		if last, ok := d.lastSent[ev.Key]; ok && time.Since(last) < time.Duration(d.cfg.CooldownSec)*time.Second {
			d.mu.Unlock()
			notifyDroppedTotal.WithLabelValues("cooldown").Inc()
			return
		}
		d.lastSent[ev.Key] = time.Now()
		d.mu.Unlock()
	}
	select {
	case d.ch <- ev:
	default:
		notifyDroppedTotal.WithLabelValues("queue_full").Inc()
	}
}

// Stop 优雅停止（尽力处理完队列中剩余事件）
func (d *Dispatcher) Stop() {
	if d == nil {
		return
	}
	select {
	case <-d.stopCh:
		return
	default:
	}
	close(d.stopCh)
	d.wg.Wait()
}

func (d *Dispatcher) loop() {
	timeout := time.Duration(d.cfg.TimeoutSec) * time.Second
	for {
		select {
		case <-d.stopCh:
			return
		case ev := <-d.ch:
			d.dispatch(&ev, timeout)
		}
	}
}

func (d *Dispatcher) dispatch(ev *Event, timeout time.Duration) {
	lvl := levelValue(ev.Level)
	for _, s := range d.senders {
		if lvl < s.MinLevel() {
			continue
		}
		if err := d.sendWithRetry(s, ev, timeout); err != nil {
			notifyFailedTotal.WithLabelValues(s.Name(), ev.Level).Inc()
			logx.Errorf("notify send failed channel=%s key=%s title=%s: %v", s.Name(), ev.Key, ev.Title, err)
			continue
		}
		notifySentTotal.WithLabelValues(s.Name(), ev.Level).Inc()
	}
}

// sendWithRetry 失败重试 1 次（短退避）；仍失败返回错误并记指标
func (d *Dispatcher) sendWithRetry(s Sender, ev *Event, timeout time.Duration) error {
	err := s.Send(ev, timeout)
	if err == nil {
		return nil
	}
	time.Sleep(500 * time.Millisecond)
	return s.Send(ev, timeout)
}

func levelValue(level string) int {
	switch level {
	case LevelCritical:
		return 3
	case LevelInfo:
		return 1
	default:
		return 2
	}
}

func parseMinLevel(s string) int {
	switch s {
	case LevelInfo:
		return 1
	case LevelCritical:
		return 3
	case LevelWarn:
		return 2
	default:
		return 2 // 默认 warn
	}
}

func levelText(level string) string {
	switch level {
	case LevelCritical:
		return "严重"
	case LevelInfo:
		return "提示"
	default:
		return "警告"
	}
}

// formatMarkdown 组装通知正文（markdown，钉钉/企微通用）
func formatMarkdown(ev *Event) (title, text string) {
	title = fmt.Sprintf("[%s] %s", levelText(ev.Level), ev.Title)
	if title == "" {
		title = "[告警]"
	}
	content := ev.Content
	if content == "" {
		content = ev.Title
	}
	text = fmt.Sprintf("### %s\n\n%s\n\n- 级别：%s\n- 来源：%s\n- 时间：%s",
		title, content, levelText(ev.Level), ev.Source, ev.Time.Format("2006-01-02 15:04:05"))
	if ev.Gateway != "" {
		text += fmt.Sprintf("\n- 网关：%s", ev.Gateway)
	}
	if ev.DeviceID > 0 {
		text += fmt.Sprintf("\n- 设备ID：%d", ev.DeviceID)
	}
	if ev.PointID > 0 {
		text += fmt.Sprintf("\n- 测点ID：%d", ev.PointID)
	}
	if ev.Key != "" {
		text += fmt.Sprintf("\n- 去重Key：`%s`", ev.Key)
	}
	return title, text
}

// plainText 组装邮件正文（纯文本）
func plainText(ev *Event) (subject, body string) {
	subject = fmt.Sprintf("[%s] %s", levelText(ev.Level), ev.Title)
	content := ev.Content
	if content == "" {
		content = ev.Title
	}
	body = fmt.Sprintf("%s\r\n\r\n级别：%s\r\n来源：%s\r\n时间：%s", content, levelText(ev.Level), ev.Source, ev.Time.Format("2006-01-02 15:04:05"))
	if ev.Gateway != "" {
		body += fmt.Sprintf("\r\n网关：%s", ev.Gateway)
	}
	if ev.DeviceID > 0 {
		body += fmt.Sprintf("\r\n设备ID：%d", ev.DeviceID)
	}
	if ev.PointID > 0 {
		body += fmt.Sprintf("\r\n测点ID：%d", ev.PointID)
	}
	return subject, body
}
