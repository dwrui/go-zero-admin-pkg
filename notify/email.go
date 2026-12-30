package notify

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// emailSender SMTP 邮件通知
type emailSender struct {
	host     string // host:port
	username string
	password string
	from     string
	to       []string
	useTLS   bool // true=465 隐式 TLS；false=明文 25 / STARTTLS 587
	minLevel int
}

func newEmailSender(cc ChannelConfig) (Sender, error) {
	if cc.SMTPHost == "" || cc.From == "" || len(cc.To) == 0 {
		return nil, fmt.Errorf("email requires smtpHost/from/to")
	}
	host := cc.SMTPHost
	if !strings.Contains(host, ":") {
		if cc.UseTLS {
			host += ":465"
		} else {
			host += ":25"
		}
	}
	return &emailSender{
		host:     host,
		username: cc.Username,
		password: cc.Password,
		from:     cc.From,
		to:       cc.To,
		useTLS:   cc.UseTLS,
		minLevel: parseMinLevel(cc.MinLevel),
	}, nil
}

func (s *emailSender) Name() string  { return "email" }
func (s *emailSender) MinLevel() int { return s.minLevel }

func (s *emailSender) Send(ev *Event, timeout time.Duration) error {
	subject, body := plainText(ev)
	raw := buildEmailRaw(s.from, s.to, subject, body)
	host, _, err := net.SplitHostPort(s.host)
	if err != nil {
		return fmt.Errorf("invalid smtp host %q: %w", s.host, err)
	}
	var auth smtp.Auth
	if s.username != "" {
		auth = smtp.PlainAuth("", s.username, s.password, host)
	}

	if s.useTLS {
		// 隐式 TLS（465）
		dialer := &net.Dialer{Timeout: timeout}
		conn, err := tls.DialWithDialer(dialer, "tcp", s.host, &tls.Config{ServerName: host})
		if err != nil {
			return fmt.Errorf("smtp tls dial %s failed: %w", s.host, err)
		}
		c, err := smtp.NewClient(conn, host)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp client failed: %w", err)
		}
		defer c.Close()
		if err := s.sendWithClient(c, auth, raw); err != nil {
			return err
		}
		return c.Quit()
	}

	// 明文 25 或 STARTTLS 587
	if conn, err := net.DialTimeout("tcp", s.host, timeout); err == nil {
		c, err := smtp.NewClient(conn, host)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp client failed: %w", err)
		}
		defer c.Close()
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(&tls.Config{ServerName: host}); err != nil {
				return fmt.Errorf("smtp starttls failed: %w", err)
			}
		}
		if err := s.sendWithClient(c, auth, raw); err != nil {
			return err
		}
		return c.Quit()
	}
	return fmt.Errorf("smtp dial %s failed", s.host)
}

func (s *emailSender) sendWithClient(c *smtp.Client, auth smtp.Auth, raw string) error {
	if auth != nil {
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(auth); err != nil {
				return fmt.Errorf("smtp auth failed: %w", err)
			}
		}
	}
	if err := c.Mail(s.from); err != nil {
		return err
	}
	for _, to := range s.to {
		if err := c.Rcpt(to); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(raw)); err != nil {
		return err
	}
	return w.Close()
}

// buildEmailRaw 组装 RFC5322 邮件（主题/正文 UTF-8 Base64 编码）
func buildEmailRaw(from string, to []string, subject, body string) string {
	var b strings.Builder
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + strings.Join(to, ", ") + "\r\n")
	b.WriteString("Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(subject)) + "?=\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return b.String()
}
