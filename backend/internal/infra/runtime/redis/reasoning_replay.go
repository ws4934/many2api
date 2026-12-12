package redis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	redisclient "github.com/redis/go-redis/v9"
)

// ReasoningReplayStore 基于 Redis 的推理回放仓储，支持多实例共享。
type ReasoningReplayStore struct {
	store *Store
}

// NewReasoningReplayStore 包装已打开的运行态 Store。
func NewReasoningReplayStore(store *Store) *ReasoningReplayStore {
	return &ReasoningReplayStore{store: store}
}

func (s *ReasoningReplayStore) redisKey(model, sessionKey string) string {
	return s.store.key("reasoning-replay", hashKeyPart(model)+":"+hashKeyPart(sessionKey))
}

func hashKeyPart(value string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(value)))
	return hex.EncodeToString(sum[:16])
}

// Read and slide the same generation atomically; a separate EXPIRE can
// otherwise shorten a replacement written between the two commands.
var getReplayScript = redisclient.NewScript(`
local value = redis.call('GET',KEYS[1])
if value and tonumber(ARGV[1])>0 then redis.call('PEXPIRE',KEYS[1],ARGV[1]) end
return value
`)

func (s *ReasoningReplayStore) Get(ctx context.Context, model, sessionKey string, now time.Time, ttl time.Duration) ([][]byte, bool, error) {
	if s == nil || s.store == nil || model == "" || sessionKey == "" {
		return nil, false, nil
	}
	_ = now
	key := s.redisKey(model, sessionKey)
	raw, err := getReplayScript.Run(ctx, s.store.client, []string{key}, ttl.Milliseconds()).Text()
	if errors.Is(err, redisclient.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var items [][]byte
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, false, err
	}
	// json.Unmarshal already produced a private copy for this caller.
	return items, true, nil
}

func (s *ReasoningReplayStore) Set(ctx context.Context, model, sessionKey string, items [][]byte, expiresAt time.Time) error {
	if s == nil || s.store == nil || model == "" || sessionKey == "" || len(items) == 0 {
		return nil
	}
	ttl := time.Until(expiresAt)
	if ttl <= 0 {
		return nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return s.store.client.Set(ctx, s.redisKey(model, sessionKey), raw, ttl).Err()
}

func (s *ReasoningReplayStore) Delete(ctx context.Context, model, sessionKey string) error {
	if s == nil || s.store == nil || model == "" || sessionKey == "" {
		return nil
	}
	return s.store.client.Del(ctx, s.redisKey(model, sessionKey)).Err()
}
