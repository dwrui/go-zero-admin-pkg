package gcoding

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dwrui/go-zero-admin-pkg/utils/db"
	"github.com/dwrui/go-zero-admin-pkg/utils/tools/grand"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/stores/redis"
)

/*
*
生成随机码方法
订单号
GenerateOrderNo "PO" PO20250117000001
设备编号
GenerateDeviceCode "EQ" EQ2025010001
合同编号
GenerateContractNo "HT" HT00001
批次编号
GenerateBatchNo "BN"BN20250117001
生成自定义编号
GenerateCode "CG", "20060102", 6 CG20250117000001
拼接参数
GenerateCodeWithParams "PO", "SH" POSH202501170001
自定义编号
GenerateCustomCode "PO", "-", 6 PO-20250117-000001
*/
var (
	codeCounter int64 = 0
	codeMutex   sync.Mutex
)

type CodeGenerator struct {
	Prefix     string
	DateLayout string
	SerialLen  int
	ResetDaily bool
	lastDate   string
}

func NewCodeGenerator(prefix string, options ...CodeOption) *CodeGenerator {
	gen := &CodeGenerator{
		Prefix:     prefix,
		DateLayout: "20060102",
		SerialLen:  4,
		ResetDaily: true,
	}
	for _, opt := range options {
		opt(gen)
	}
	return gen
}

type CodeOption func(*CodeGenerator)

func WithDateLayout(layout string) CodeOption {
	return func(g *CodeGenerator) {
		g.DateLayout = layout
	}
}

func WithSerialLen(length int) CodeOption {
	return func(g *CodeGenerator) {
		g.SerialLen = length
	}
}

func WithResetDaily(reset bool) CodeOption {
	return func(g *CodeGenerator) {
		g.ResetDaily = reset
	}
}

func (g *CodeGenerator) Generate() string {
	return g.GenerateWithSerial(0)
}

func (g *CodeGenerator) GenerateWithSerial(serial int64) string {
	now := time.Now()
	dateStr := ""
	if g.DateLayout != "" {
		dateStr = now.Format(g.DateLayout)
	}

	codeMutex.Lock()
	defer codeMutex.Unlock()

	if g.ResetDaily && g.lastDate != dateStr {
		codeCounter = 0
		g.lastDate = dateStr
	}

	if serial > 0 {
		codeCounter = serial
	} else {
		codeCounter++
	}

	serialStr := fmt.Sprintf("%0*d", g.SerialLen, codeCounter)

	var parts []string
	if g.Prefix != "" {
		parts = append(parts, g.Prefix)
	}
	if dateStr != "" {
		parts = append(parts, dateStr)
	}
	parts = append(parts, serialStr)

	return strings.Join(parts, "")
}

func (g *CodeGenerator) GenerateWithTime() string {
	now := time.Now()
	timeStr := now.Format("150405")

	codeMutex.Lock()
	defer codeMutex.Unlock()

	codeCounter++

	serialStr := fmt.Sprintf("%0*d", g.SerialLen, codeCounter)

	var parts []string
	if g.Prefix != "" {
		parts = append(parts, g.Prefix)
	}
	parts = append(parts, timeStr)
	parts = append(parts, serialStr)

	return strings.Join(parts, "")
}

func (g *CodeGenerator) GenerateWithRandom() string {
	now := time.Now()
	dateStr := ""
	if g.DateLayout != "" {
		dateStr = now.Format(g.DateLayout)
	}

	randomStr := grand.S(g.SerialLen)

	var parts []string
	if g.Prefix != "" {
		parts = append(parts, g.Prefix)
	}
	if dateStr != "" {
		parts = append(parts, dateStr)
	}
	parts = append(parts, randomStr)

	return strings.Join(parts, "")
}

func GenerateOrderNo(prefix string) string {
	gen := NewCodeGenerator(prefix, WithSerialLen(6))
	return gen.Generate()
}

func GenerateDeviceCode(prefix string) string {
	gen := NewCodeGenerator(prefix, WithDateLayout("200601"), WithSerialLen(4))
	return gen.Generate()
}

func GenerateContractNo(prefix string) string {
	gen := NewCodeGenerator(prefix, WithSerialLen(5))
	return gen.Generate()
}

func GenerateBatchNo(prefix string) string {
	gen := NewCodeGenerator(prefix, WithDateLayout("20060102"), WithSerialLen(3))
	return gen.Generate()
}

func GenerateCode(prefix string, dateLayout string, serialLen int) string {
	gen := NewCodeGenerator(prefix, WithDateLayout(dateLayout), WithSerialLen(serialLen))
	return gen.Generate()
}

func GenerateCodeWithParams(params ...string) string {
	now := time.Now()
	dateStr := now.Format("20060102")

	codeMutex.Lock()
	codeCounter++
	counter := codeCounter
	codeMutex.Unlock()

	serialStr := fmt.Sprintf("%04d", counter)

	var parts []string
	for _, p := range params {
		if p != "" {
			parts = append(parts, p)
		}
	}
	parts = append(parts, dateStr, serialStr)

	return strings.Join(parts, "")
}

func GenerateCustomCode(prefix string, middle string, serialLen int) string {
	now := time.Now()
	dateStr := now.Format("20060102")

	codeMutex.Lock()
	codeCounter++
	counter := codeCounter
	codeMutex.Unlock()

	serialStr := fmt.Sprintf("%0*d", serialLen, counter)

	return fmt.Sprintf("%s%s%s%s", prefix, middle, dateStr, serialStr)
}

// ==================== 持久化流水号（Redis 原子自增 + 数据库兜底） ====================
// 说明：原 Generate* 系列使用进程内计数器，重启后归零会导致单号重复。
// Ex 系列以「business_id + 前缀 + 日期」为序列键，优先使用 Redis INCR 取号，重启/多实例都安全；
// Redis 不可用时回退到数据库最大号 +1；Redis 首次使用时用数据库中已有最大号播种，避免切换后重号。
// 数据库查询与 Redis key 均带 business_id，保证不同公司（租户）的单号各自独立连续。

const codeSeqTTLSeconds = 3 * 24 * 3600

var (
	globalRedis *redis.Redis
	redisMutex  sync.RWMutex
)

// SetRedis 注册全局 Redis 客户端，各服务在启动时调用。
func SetRedis(rds *redis.Redis) {
	redisMutex.Lock()
	globalRedis = rds
	redisMutex.Unlock()
}

func currentRedis() *redis.Redis {
	redisMutex.RLock()
	defer redisMutex.RUnlock()
	return globalRedis
}

// nextSerial 取下一个流水号：Redis INCR 优先，失败回退数据库。
// businessId 用于多租户隔离：Redis key 与数据库查询条件都带上 business_id。
func nextSerial(ctx context.Context, businessId int64, table, field, codePrefix string) int64 {
	if ctx == nil {
		ctx = context.Background()
	}
	if rds := currentRedis(); rds != nil {
		key := fmt.Sprintf("gcoding:seq:%d:%s", businessId, codePrefix)
		exists, err := rds.ExistsCtx(ctx, key)
		if err == nil {
			if !exists {
				// 首次使用该序列键：用数据库中已有最大号播种，后续 INCR 从 max+1 开始
				seed := queryMaxSerial(ctx, businessId, table, field, codePrefix)
				_, _ = rds.SetnxExCtx(ctx, key, strconv.FormatInt(seed, 10), codeSeqTTLSeconds)
			}
			seq, incrErr := rds.IncrCtx(ctx, key)
			if incrErr == nil {
				return seq
			}
			logx.Errorf("gcoding: redis incr failed, key=%s err=%v", key, incrErr)
		} else {
			logx.Errorf("gcoding: redis exists failed, key=%s err=%v", key, err)
		}
	}
	return queryMaxSerial(ctx, businessId, table, field, codePrefix) + 1
}

// queryMaxSerial 查询目标表中指定 business_id 下以 codePrefix 开头的最大流水号，查不到返回 0。
func queryMaxSerial(ctx context.Context, businessId int64, table, field, codePrefix string) int64 {
	if table == "" || field == "" || codePrefix == "" {
		return 0
	}
	if !isSafeIdent(table) || !isSafeIdent(field) {
		logx.Errorf("gcoding: unsafe table or field, table=%s field=%s", table, field)
		return 0
	}
	dbm := db.GetDB()
	if dbm == nil {
		return 0
	}
	fullTable := table
	if p := dbm.GetTablePrefix(); p != "" && !strings.HasPrefix(table, p) {
		fullTable = p + table
	}
	query := fmt.Sprintf("SELECT MAX(CAST(SUBSTRING(`%s`, ?) AS UNSIGNED)) FROM `%s` WHERE `%s` LIKE ? AND `business_id` = ?", field, fullTable, field)
	rows, err := dbm.QueryRaw(ctx, query, len(codePrefix)+1, codePrefix+"%", businessId)
	if err != nil {
		logx.Errorf("gcoding: query max serial failed table=%s field=%s business_id=%d err=%v", fullTable, field, businessId, err)
		return 0
	}
	defer rows.Close()
	if rows.Next() {
		var maxSerial sql.NullInt64
		if scanErr := rows.Scan(&maxSerial); scanErr == nil && maxSerial.Valid {
			return maxSerial.Int64
		}
	}
	return 0
}

func isSafeIdent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

// GenerateCustomCodeEx 生成「前缀-日期-流水」单号（Redis 持久化，按 business_id 隔离，重启不重号）
func GenerateCustomCodeEx(ctx context.Context, businessId int64, table, field, prefix, middle string, serialLen int) string {
	dateStr := time.Now().Format("20060102")
	codePrefix := prefix + middle + dateStr
	serial := nextSerial(ctx, businessId, table, field, codePrefix)
	return codePrefix + fmt.Sprintf("%0*d", serialLen, serial)
}

// GenerateOrderNoEx 生成订单号：前缀+日期(20060102)+6位流水
func GenerateOrderNoEx(ctx context.Context, businessId int64, table, field, prefix string) string {
	codePrefix := prefix + time.Now().Format("20060102")
	serial := nextSerial(ctx, businessId, table, field, codePrefix)
	return codePrefix + fmt.Sprintf("%06d", serial)
}

// GenerateDeviceCodeEx 生成设备编号：前缀+日期(200601)+4位流水
func GenerateDeviceCodeEx(ctx context.Context, businessId int64, table, field, prefix string) string {
	codePrefix := prefix + time.Now().Format("200601")
	serial := nextSerial(ctx, businessId, table, field, codePrefix)
	return codePrefix + fmt.Sprintf("%04d", serial)
}

// GenerateContractNoEx 生成合同编号：前缀+5位流水
func GenerateContractNoEx(ctx context.Context, businessId int64, table, field, prefix string) string {
	serial := nextSerial(ctx, businessId, table, field, prefix)
	return prefix + fmt.Sprintf("%05d", serial)
}

// GenerateBatchNoEx 生成批次编号：前缀+日期(20060102)+3位流水
func GenerateBatchNoEx(ctx context.Context, businessId int64, table, field, prefix string) string {
	codePrefix := prefix + time.Now().Format("20060102")
	serial := nextSerial(ctx, businessId, table, field, codePrefix)
	return codePrefix + fmt.Sprintf("%03d", serial)
}

// GenerateCodeEx 生成自定义编号：前缀+日期+流水
func GenerateCodeEx(ctx context.Context, businessId int64, table, field, prefix, dateLayout string, serialLen int) string {
	dateStr := ""
	if dateLayout != "" {
		dateStr = time.Now().Format(dateLayout)
	}
	codePrefix := prefix + dateStr
	serial := nextSerial(ctx, businessId, table, field, codePrefix)
	return codePrefix + fmt.Sprintf("%0*d", serialLen, serial)
}

// GenerateCodeWithParamsEx 生成拼接参数编号：参数+日期(20060102)+4位流水
func GenerateCodeWithParamsEx(ctx context.Context, businessId int64, table, field string, params ...string) string {
	var parts []string
	for _, p := range params {
		if p != "" {
			parts = append(parts, p)
		}
	}
	codePrefix := strings.Join(parts, "") + time.Now().Format("20060102")
	serial := nextSerial(ctx, businessId, table, field, codePrefix)
	return codePrefix + fmt.Sprintf("%04d", serial)
}
