package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// weComSender 企业微信群机器人（webhook）
type weComSender struct {
	webhook  string
	minLevel int
	client   *http.Client
}

func newWeComSender(cc ChannelConfig) (Sender, error) {
	if cc.Webhook == "" {
		return nil, fmt.Errorf("wecom webhook is empty")
	}
	return &weComSender{
		webhook:  cc.Webhook,
		minLevel: parseMinLevel(cc.MinLevel),
		client:   &http.Client{},
	}, nil
}

func (s *weComSender) Name() string  { return "wecom" }
func (s *weComSender) MinLevel() int { return s.minLevel }

func (s *weComSender) Send(ev *Event, timeout time.Duration) error {
	_, text := formatMarkdown(ev)
	// 企业微信 markdown 内容上限 4096 字节，超出截断（按字节安全截断由简单截断兜底）
	if len(text) > 4000 {
		text = text[:4000] + "\n...(truncated)"
	}
	payload := map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]string{"content": text},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webhook, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("wecom http %d: %s", resp.StatusCode, string(rb))
	}
	var r struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(rb, &r); err != nil {
		return fmt.Errorf("wecom response parse failed: %w body=%s", err, string(rb))
	}
	if r.ErrCode != 0 {
		return fmt.Errorf("wecom errcode=%d errmsg=%s", r.ErrCode, r.ErrMsg)
	}
	return nil
}
