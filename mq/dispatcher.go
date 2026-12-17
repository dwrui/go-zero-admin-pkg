package mq

import (
	"context"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
)

func (c *client) loop(ctx context.Context) {
	c.scanOnce(ctx)
	ticker := time.NewTicker(time.Duration(c.opts.outbox.ScanInterval) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.scanOnce(ctx)
		}
	}
}

func (c *client) scanOnce(ctx context.Context) {
	defer func() {
		if err := recover(); err != nil {
			logx.Errorf("mq dispatcher panic: %v", err)
		}
	}()

	if err := c.store.recoverExpiredLocks(ctx); err != nil {
		logx.Errorf("mq recover expired locks failed: %v", err)
	}
	events, err := c.store.fetchCandidates(ctx, c.opts.outbox.BatchSize)
	if err != nil {
		logx.Errorf("mq fetch candidates failed: %v", err)
		return
	}

	lockTTL := time.Duration(c.opts.outbox.LockTTL) * time.Second
	for _, event := range events {
		if ctx.Err() != nil {
			return
		}
		claimed, err := c.store.claim(ctx, event.Id, c.worker, lockTTL)
		if err != nil {
			logx.Errorf("mq claim event %d failed: %v", event.Id, err)
			continue
		}
		if !claimed {
			continue
		}
		msg := event.message()
		err = c.brk.Do(func() error {
			if c.broker != nil {
				return c.broker.publish(ctx, msg)
			}
			return c.handleMessage(ctx, msg)
		})
		if err != nil {
			retryCount := event.RetryCount + 1
			nextRetry := time.Now().Add(backoffDuration(retryCount))
			logx.Errorf("mq event %d (%s) failed: %v", event.Id, event.EventType, err)
			if markErr := c.store.markFailed(ctx, event.Id, retryCount, nextRetry, err.Error(), c.opts.outbox.MaxRetry); markErr != nil {
				logx.Errorf("mq mark failed event %d error: %v", event.Id, markErr)
			}
			continue
		}
		if err := c.store.markSent(ctx, event.Id, c.worker); err != nil {
			logx.Errorf("mq mark sent event %d error: %v", event.Id, err)
		}
	}
}

// backoffDuration 指数退避：2^retry 秒，单次上限 1 小时
func backoffDuration(retryCount int64) time.Duration {
	if retryCount <= 0 {
		retryCount = 1
	}
	if retryCount > 12 {
		retryCount = 12
	}
	seconds := int64(1) << uint(retryCount)
	if seconds > 3600 {
		seconds = 3600
	}
	return time.Duration(seconds) * time.Second
}

func timeAfter(seconds int) <-chan time.Time {
	return time.After(time.Duration(seconds) * time.Second)
}

func durationMillis(milliseconds int64) time.Duration {
	if milliseconds <= 0 {
		milliseconds = 30000
	}
	return time.Duration(milliseconds) * time.Millisecond
}
