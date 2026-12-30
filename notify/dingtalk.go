package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// dingTalkSender 钉钉群机器人（webhook，可选加签）
type dingTalkSender struct {
	webhook   string
	secret    string
	atMobiles []string
	minLevel  int
	client    *http.Client
}

func newDingTalkSender(cc ChannelConfig) (Sender, error) {
	if cc.Webhook == "" {
		return nil, fmt.Errorf("dingtalk webhook is empty")
	}
	return &dingTalkSender{
		webhook:   cc.Webhook,
		secret:    cc.Secret,
		atMobiles: cc.AtMobiles,
		minLevel:  parseMinLevel(cc.MinLevel),
		client:    &http.Client{},
	}, nil
}

func (s *dingTalkSender) Name() string  { return "dingtalk" }
func (s *dingTalkSender) MinLevel() int { return s.minLevel }

// signURL 钉钉加签：timestamp + "\n" + secret 做 HMAC-SHA256，Base64 后 URL 编码拼到 webhook 上
func (s *dingTalkSender) signURL() string {
	if s.secret == "" {
		return s.webhook
	}
	ts := time.Now().UnixMilli()
	stringToSign := fmt.Sprintf("%d\n%s", ts, s.secret)
	mac := hmac.New(sha256.New, []byte(s.secret))
	mac.Write([]byte(stringToSign))
	sign := url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	sep := "?"
	if bytes.Contains([]byte(s.webhook), []byte("?")) {
		sep = "&"
	}
	return fmt.Sprintf("%s%stimestamp=%d&sign=%s", s.webhook, sep, ts, sign)
}

func (s *dingTalkSender) Send(ev *Event, timeout time.Duration) error {
	title, text := formatMarkdown(ev)
	payload := map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"title": title,
			"text":  text,
		},
	}
	if len(s.atMobiles) > 0 {
		payload["at"] = map[string]any{
			"atMobiles": s.atMobiles,
			"isAtAll":   false,
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.signURL(), bytes.NewReader(body))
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
		return fmt.Errorf("dingtalk http %d: %s", resp.StatusCode, string(rb))
	}
	var r struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(rb, &r); err != nil {
		return fmt.Errorf("dingtalk response parse failed: %w body=%s", err, string(rb))
	}
	if r.ErrCode != 0 {
		return fmt.Errorf("dingtalk errcode=%d errmsg=%s", r.ErrCode, r.ErrMsg)
	}
	return nil
}
