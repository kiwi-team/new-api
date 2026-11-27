package model

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/go-redis/redis/v8"
	"gorm.io/gorm/clause"
)

var alertRedisPrefix atomic.Value

// InitializeAlertNamespace must finish before producers or workers start. It
// persists a random identity instead of mixing independent databases in Redis.
func InitializeAlertNamespace(ctx context.Context) error {
	row := AlertDeployment{ID: 1, Namespace: common.GetUUID()}
	if err := DB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return err
	}
	if err := DB.WithContext(ctx).First(&row, 1).Error; err != nil {
		return err
	}
	if len(row.Namespace) < 16 || strings.ContainsAny(row.Namespace, "/\\:") {
		return errors.New("invalid alert deployment namespace")
	}
	alertRedisPrefix.Store(row.Namespace + ":new-api:alerts:v2:")
	return nil
}

func AlertRedisKey(suffix string) string {
	prefix, _ := alertRedisPrefix.Load().(string)
	return prefix + suffix
}

// Reserve both destination limits atomically; retries never spend only one window.
var reserveAlertRate = redis.NewScript(`local a=tonumber(redis.call('GET',KEYS[1]) or 0); local b=tonumber(redis.call('GET',KEYS[2]) or 0)
if a>=tonumber(ARGV[1]) or b>=tonumber(ARGV[2]) then return 0 end
redis.call('INCR',KEYS[1]); redis.call('EXPIRE',KEYS[1],120);redis.call('INCR',KEYS[2]);redis.call('EXPIRE',KEYS[2],2);return 1`)

func ReserveAlertNotification(ctx context.Context, target AlertTarget, priority int, now time.Time) (bool, error) {
	if !common.RedisEnabled || common.RDB == nil {
		return false, errors.New("alert rate limiter unavailable")
	}
	minute, second := 20, 2
	if priority <= 1 {
		minute, second = 60, 5
	}
	if target.Type == "wecom" {
		minute = 10
		if priority <= 1 {
			minute = 20
		}
	}
	dest := target.RateKey
	if dest == "" {
		dest = AlertIdentity("target", target.ID)
	}
	prefix := AlertRedisKey("{" + dest + "}:limit:")
	n, err := reserveAlertRate.Run(ctx, common.RDB, []string{prefix + "m" + strconv.FormatInt(now.Unix()/60, 10), prefix + "s" + strconv.FormatInt(now.Unix(), 10)}, minute, second).Int()
	return n == 1, err
}
