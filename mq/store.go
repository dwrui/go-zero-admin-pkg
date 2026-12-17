package mq

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/dwrui/go-zero-admin-pkg/utils/db"
	"github.com/dwrui/go-zero-admin-pkg/utils/ga"
)

// outbox 状态，与工作流发件箱表保持一致
const (
	statusPending int64 = 0
	statusSent    int64 = 1
	statusFailed  int64 = 2
	statusDead    int64 = 3
	statusDiscard int64 = 4
)

var tableNamePattern = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// store outbox 表操作
type store struct {
	db    *db.DBManager
	table string
}

func newStore(database *db.DBManager, table string) (*store, error) {
	if database == nil {
		return nil, fmt.Errorf("mq: 数据库未初始化")
	}
	if !tableNamePattern.MatchString(table) {
		return nil, fmt.Errorf("mq: 非法的 outbox 表名 %q", table)
	}
	return &store{db: database, table: table}, nil
}

// insert 写入发件箱，session 非空时使用事务
func (s *store) insert(ctx context.Context, session *db.Session, msg Message) error {
	row, err := buildRow(msg)
	if err != nil {
		return err
	}
	var res *db.QueryResult
	if session != nil {
		res = session.Model(s.table).Save(ctx, row)
	} else {
		res = s.db.Model(s.table).Save(ctx, row)
	}
	return res.GetError()
}

// record 发件箱记录
type record struct {
	Id          int64        `db:"id"`
	EventId     string       `db:"event_id"`
	EventType   string       `db:"event_type"`
	BizKey      string       `db:"biz_key"`
	InstanceSeq int64        `db:"instance_seq"`
	BusinessId  int64        `db:"business_id"`
	Payload     string       `db:"payload"`
	Status      int64        `db:"status"`
	RetryCount  int64        `db:"retry_count"`
	NextRetryAt sql.NullTime `db:"next_retry_at"`
	LockedBy    string       `db:"locked_by"`
	LockedUntil sql.NullTime `db:"locked_until"`
	LastError   string       `db:"last_error"`
	DeadReason  string       `db:"dead_reason"`
	HandledBy   string       `db:"handled_by"`
	HandledTime sql.NullTime `db:"handled_time"`
	CreateTime  sql.NullTime `db:"create_time"`
	SentAt      sql.NullTime `db:"sent_at"`
}

func (r *record) message() Message {
	occurredAt := r.CreateTime.Time
	return Message{
		EventID:     r.EventId,
		EventType:   r.EventType,
		BizKey:      r.BizKey,
		InstanceSeq: r.InstanceSeq,
		BusinessID:  r.BusinessId,
		OccurredAt:  occurredAt,
		Payload:     []byte(r.Payload),
	}
}

func buildRow(msg Message) (ga.Map, error) {
	if msg.EventType == "" {
		return nil, fmt.Errorf("mq: event_type 不能为空")
	}
	payload := msg.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	if !json.Valid(payload) {
		return nil, fmt.Errorf("mq: payload 必须是合法 JSON")
	}
	now := time.Now()
	if msg.OccurredAt.IsZero() {
		msg.OccurredAt = now
	}
	eventID := msg.EventID
	if eventID == "" {
		eventID = buildEventID(msg.EventType, msg.BizKey, msg.InstanceSeq, now)
	}
	return ga.Map{
		"event_id":      eventID,
		"event_type":    msg.EventType,
		"legacy_topic":  "",
		"biz_key":       msg.BizKey,
		"instance_seq":  msg.InstanceSeq,
		"business_id":   msg.BusinessID,
		"payload":       string(payload),
		"status":        statusPending,
		"retry_count":   0,
		"next_retry_at": now,
		"locked_by":     "",
		"last_error":    "",
		"dead_reason":   "",
		"replay_count":  0,
		"handled_by":    "",
		"create_time":   now,
	}, nil
}

func buildEventID(eventType, bizKey string, seq int64, now time.Time) string {
	raw := fmt.Sprintf("%s:%s:%d:%d", eventType, bizKey, seq, now.UnixNano())
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (s *store) fetchCandidates(ctx context.Context, limit int64) ([]*record, error) {
	if limit <= 0 {
		limit = 100
	}
	query := fmt.Sprintf("SELECT * FROM `%s` WHERE `status` IN (0, 2) "+
		"AND (`next_retry_at` IS NULL OR `next_retry_at` <= NOW()) ORDER BY `id` ASC LIMIT ?", s.table)
	var list []*record
	if err := s.db.Query(ctx, &list, query, limit); err != nil {
		return nil, err
	}
	return list, nil
}

func (s *store) claim(ctx context.Context, id int64, worker string, lockTTL time.Duration) (bool, error) {
	if lockTTL <= 0 {
		lockTTL = 60 * time.Second
	}
	query := fmt.Sprintf("UPDATE `%s` SET `status` = 1, `locked_by` = ?, `locked_until` = ? "+
		"WHERE `id` = ? AND `status` IN (0, 2) AND (`next_retry_at` IS NULL OR `next_retry_at` <= NOW())", s.table)
	result, err := s.db.Exec(ctx, query, worker, time.Now().Add(lockTTL), id)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

func (s *store) markSent(ctx context.Context, id int64, worker string) error {
	query := fmt.Sprintf("UPDATE `%s` SET `status` = 1, `handled_by` = ?, `handled_time` = NOW(), "+
		"`sent_at` = NOW(), `locked_by` = '', `locked_until` = NULL, `last_error` = '' WHERE `id` = ? AND `status` = 1", s.table)
	_, err := s.db.Exec(ctx, query, worker, id)
	return err
}

func (s *store) markFailed(ctx context.Context, id, retryCount int64, nextRetry time.Time, errMsg string, maxRetry int64) error {
	if maxRetry > 0 && retryCount >= maxRetry {
		query := fmt.Sprintf("UPDATE `%s` SET `status` = 3, `retry_count` = ?, `last_error` = ?, "+
			"`dead_reason` = ?, `locked_by` = '', `locked_until` = NULL WHERE `id` = ?", s.table)
		_, err := s.db.Exec(ctx, query, retryCount, truncate(errMsg, 1000), truncate(errMsg, 500), id)
		return err
	}
	query := fmt.Sprintf("UPDATE `%s` SET `status` = 2, `retry_count` = ?, `next_retry_at` = ?, "+
		"`last_error` = ?, `locked_by` = '', `locked_until` = NULL WHERE `id` = ?", s.table)
	_, err := s.db.Exec(ctx, query, retryCount, nextRetry, truncate(errMsg, 1000), id)
	return err
}

func (s *store) recoverExpiredLocks(ctx context.Context) error {
	query := fmt.Sprintf("UPDATE `%s` SET `status` = 2, `locked_by` = '', `locked_until` = NULL "+
		"WHERE `status` = 1 AND `locked_until` IS NOT NULL AND `locked_until` < NOW()", s.table)
	_, err := s.db.Exec(ctx, query)
	return err
}

func truncate(value string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}
