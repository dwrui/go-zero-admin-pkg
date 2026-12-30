package notify

import (
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeSender struct {
	name     string
	minLevel int
	count    atomic.Int32
	last     atomic.Value
}

func (f *fakeSender) Name() string  { return f.name }
func (f *fakeSender) MinLevel() int { return f.minLevel }
func (f *fakeSender) Send(ev *Event, timeout time.Duration) error {
	f.count.Add(1)
	f.last.Store(ev.Title)
	return nil
}

func newTestDispatcher(cooldown int, senders ...Sender) *Dispatcher {
	d := &Dispatcher{
		cfg:      Config{Enabled: true, CooldownSec: cooldown, QueueSize: 32, TimeoutSec: 1},
		senders:  senders,
		ch:       make(chan Event, 32),
		lastSent: make(map[string]time.Time),
		stopCh:   make(chan struct{}),
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.loop()
	}()
	return d
}

func TestDispatcherCooldownAndLevelFilter(t *testing.T) {
	// 渠道 minLevel=warn：info 事件不应发送
	fs := &fakeSender{name: "fake", minLevel: parseMinLevel("warn")}
	d := newTestDispatcher(300, fs)
	defer d.Stop()

	// 同 key 只发一次
	d.Send(Event{Key: "alarm:1:2", Level: LevelWarn, Title: "t1", Source: "threshold"})
	d.Send(Event{Key: "alarm:1:2", Level: LevelWarn, Title: "t2", Source: "threshold"})
	// 低级别被过滤
	d.Send(Event{Key: "alarm:1:3", Level: LevelInfo, Title: "t3", Source: "threshold"})
	// 不同 key 正常发送
	d.Send(Event{Key: "offline:9", Level: LevelCritical, Title: "t4", Source: "offline"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fs.count.Load() < 2 {
		time.Sleep(20 * time.Millisecond)
	}
	// 等一小会儿确认不会再多发（冷却/过滤生效）
	time.Sleep(150 * time.Millisecond)
	if got := fs.count.Load(); got != 2 {
		t.Fatalf("expect 2 sends (cooldown + level filter), got %d", got)
	}
}

func TestDingTalkSignURL(t *testing.T) {
	s := &dingTalkSender{webhook: "https://oapi.dingtalk.com/robot/send?access_token=abc", secret: "SECtest"}
	u, err := url.Parse(s.signURL())
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	q := u.Query()
	if q.Get("access_token") != "abc" || q.Get("timestamp") == "" || q.Get("sign") == "" {
		t.Fatalf("unexpected signed url: %s", u.String())
	}
}

func TestBuildEmailRaw(t *testing.T) {
	raw := buildEmailRaw("a@example.com", []string{"b@example.com"}, "测试告警", "告警正文")
	if !strings.Contains(raw, "From: a@example.com") || !strings.Contains(raw, "To: b@example.com") {
		t.Fatalf("missing headers: %s", raw)
	}
	if !strings.Contains(raw, "Subject: =?UTF-8?B?") || !strings.Contains(raw, "Content-Transfer-Encoding: base64") {
		t.Fatalf("missing subject/encoding: %s", raw)
	}
}

func TestFormatMarkdown(t *testing.T) {
	ev := &Event{Level: LevelCritical, Title: "设备 1 离线", Content: "通信中断", Source: "offline", DeviceID: 1, Time: time.Now()}
	title, text := formatMarkdown(ev)
	if !strings.Contains(title, "严重") || !strings.Contains(text, "设备 1 离线") || !strings.Contains(text, "offline") {
		t.Fatalf("unexpected markdown: title=%s text=%s", title, text)
	}
}
