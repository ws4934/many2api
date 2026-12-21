package memory

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

const (
	maxEntries        = 10000
	maxDeviceSessions = 1000
	shardCount        = 64
)

type rateWindow struct {
	startedAt time.Time
	count     int
}

// RateLimiter 提供单实例固定分钟窗口限流。
type RateLimiter struct {
	shards [shardCount]rateShard
}

type rateShard struct {
	mu      sync.Mutex
	windows map[string]rateWindow
}

func NewRateLimiter() *RateLimiter {
	limiter := &RateLimiter{}
	for index := range limiter.shards {
		limiter.shards[index].windows = make(map[string]rateWindow)
	}
	return limiter
}

func (r *RateLimiter) Allow(_ context.Context, key string, limit int, now time.Time) (bool, error) {
	if limit <= 0 {
		return true, nil
	}
	shard := &r.shards[shardIndex(key)]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	window := shard.windows[key]
	if window.startedAt.IsZero() || now.Sub(window.startedAt) >= time.Minute {
		window = rateWindow{startedAt: now, count: 0}
	}
	if window.count >= limit {
		shard.windows[key] = window
		return false, nil
	}
	window.count++
	shard.windows[key] = window
	if len(shard.windows) > maxEntriesPerShard() {
		cleanupRateShard(shard, now)
	}
	return true, nil
}

func cleanupRateShard(shard *rateShard, now time.Time) {
	for key, window := range shard.windows {
		if now.Sub(window.startedAt) >= time.Minute {
			delete(shard.windows, key)
		}
	}
	for len(shard.windows) > maxEntriesPerShard() {
		var oldestKey string
		var oldest time.Time
		for key, window := range shard.windows {
			if oldestKey == "" || window.startedAt.Before(oldest) {
				oldestKey = key
				oldest = window.startedAt
			}
		}
		delete(shard.windows, oldestKey)
	}
}

// ConcurrencyLimiter 提供单实例并发租约。
type ConcurrencyLimiter struct {
	shards        [shardCount]concurrencyShard
	snapshotCache sync.Pool
}

type snapshotSlot struct {
	next  int // 1-based index of the next key in this shard; zero ends the chain.
	count int
}

type concurrencyShard struct {
	mu     sync.Mutex
	counts map[string]int
}

func NewConcurrencyLimiter() *ConcurrencyLimiter {
	limiter := &ConcurrencyLimiter{}
	for index := range limiter.shards {
		limiter.shards[index].counts = make(map[string]int)
	}
	limiter.snapshotCache.New = func() any { return new([]snapshotSlot) }
	return limiter
}

func (l *ConcurrencyLimiter) Acquire(_ context.Context, key string, limit int) (func(), bool, error) {
	if limit <= 0 {
		return func() {}, true, nil
	}
	shard := &l.shards[shardIndex(key)]
	shard.mu.Lock()
	if shard.counts[key] >= limit {
		shard.mu.Unlock()
		return nil, false, nil
	}
	shard.counts[key]++
	shard.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			shard.mu.Lock()
			defer shard.mu.Unlock()
			shard.counts[key]--
			if shard.counts[key] <= 0 {
				delete(shard.counts, key)
			}
		})
	}, true, nil
}

func (l *ConcurrencyLimiter) Current(_ context.Context, key string) (int, error) {
	shard := &l.shards[shardIndex(key)]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	return shard.counts[key], nil
}

func (l *ConcurrencyLimiter) CurrentMany(_ context.Context, keys []string) (map[string]int, error) {
	if len(keys) == 0 {
		return map[string]int{}, nil
	}
	buffer := l.snapshotCache.Get().(*[]snapshotSlot)
	slots := *buffer
	if cap(slots) < len(keys) {
		slots = make([]snapshotSlot, len(keys))
	} else {
		slots = slots[:len(keys)]
	}

	// Hash each key once. Each shard gets one chain of indices into the
	// caller's slice, so the pool never retains account strings.
	var heads [shardCount]int
	for i, key := range keys {
		shard := shardIndex(key)
		slots[i] = snapshotSlot{next: heads[shard]}
		heads[shard] = i + 1
	}
	active := 0
	for index, head := range heads {
		if head == 0 {
			continue
		}
		shard := &l.shards[index]
		shard.mu.Lock()
		if len(shard.counts) == 0 {
			shard.mu.Unlock()
			continue
		}
		for i := head - 1; i >= 0; i = slots[i].next - 1 {
			slots[i].count = shard.counts[keys[i]]
			if slots[i].count > 0 {
				active++
			}
		}
		shard.mu.Unlock()
	}

	// Allocate only for active leases, outside all shard locks.
	values := make(map[string]int, active)
	if active > 0 {
		for i, slot := range slots {
			if slot.count > 0 {
				values[keys[i]] = slot.count
			}
		}
	}
	if cap(slots) <= maxEntries {
		*buffer = slots[:0]
		l.snapshotCache.Put(buffer)
	}
	return values, nil
}

type stickyBinding struct {
	accountID uint64
	expiresAt time.Time
}

// StickyStore 提供有界的单实例会话粘滞状态。
type StickyStore struct {
	shards [shardCount]stickyShard
}

type stickyShard struct {
	mu       sync.Mutex
	bindings map[string]stickyBinding
}

func NewStickyStore() *StickyStore {
	store := &StickyStore{}
	for index := range store.shards {
		store.shards[index].bindings = make(map[string]stickyBinding)
	}
	return store
}

func (s *StickyStore) Get(_ context.Context, affinityKey string, now time.Time) (uint64, bool, error) {
	shard := &s.shards[shardIndex(affinityKey)]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	binding, ok := shard.bindings[affinityKey]
	if !ok {
		return 0, false, nil
	}
	if !now.Before(binding.expiresAt) {
		delete(shard.bindings, affinityKey)
		return 0, false, nil
	}
	return binding.accountID, true, nil
}

func (s *StickyStore) Bind(_ context.Context, affinityKey string, proposedAccountID uint64, now, expiresAt time.Time) (uint64, error) {
	if affinityKey == "" || proposedAccountID == 0 || !now.Before(expiresAt) {
		return proposedAccountID, nil
	}
	shard := &s.shards[shardIndex(affinityKey)]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if binding, ok := shard.bindings[affinityKey]; ok && now.Before(binding.expiresAt) {
		binding.expiresAt = expiresAt
		shard.bindings[affinityKey] = binding
		return binding.accountID, nil
	}
	shard.bindings[affinityKey] = stickyBinding{accountID: proposedAccountID, expiresAt: expiresAt}
	pruneStickyBindingsLocked(shard, now)
	return proposedAccountID, nil
}

func (s *StickyStore) Set(_ context.Context, affinityKey string, accountID uint64, expiresAt time.Time) error {
	if affinityKey == "" {
		return nil
	}
	shard := &s.shards[shardIndex(affinityKey)]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	shard.bindings[affinityKey] = stickyBinding{accountID: accountID, expiresAt: expiresAt}
	pruneStickyBindingsLocked(shard, time.Now())
	return nil
}

func pruneStickyBindingsLocked(shard *stickyShard, now time.Time) {
	if len(shard.bindings) > maxEntriesPerShard() {
		for key, binding := range shard.bindings {
			if !now.Before(binding.expiresAt) {
				delete(shard.bindings, key)
			}
		}
		for len(shard.bindings) > maxEntriesPerShard() {
			var oldestKey string
			var oldest time.Time
			for key, binding := range shard.bindings {
				if oldestKey == "" || binding.expiresAt.Before(oldest) {
					oldestKey = key
					oldest = binding.expiresAt
				}
			}
			delete(shard.bindings, oldestKey)
		}
	}
}

func (s *StickyStore) DeleteByAccount(_ context.Context, accountID uint64) error {
	for index := range s.shards {
		shard := &s.shards[index]
		shard.mu.Lock()
		for key, binding := range shard.bindings {
			if binding.accountID == accountID {
				delete(shard.bindings, key)
			}
		}
		shard.mu.Unlock()
	}
	return nil
}

func (s *StickyStore) DeleteByAccounts(_ context.Context, accountIDs []uint64) error {
	ids := make(map[uint64]struct{}, len(accountIDs))
	for _, accountID := range accountIDs {
		if accountID != 0 {
			ids[accountID] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	for index := range s.shards {
		shard := &s.shards[index]
		shard.mu.Lock()
		for key, binding := range shard.bindings {
			if _, remove := ids[binding.accountID]; remove {
				delete(shard.bindings, key)
			}
		}
		shard.mu.Unlock()
	}
	return nil
}

func shardIndex(key string) uint32 {
	const offset32 = uint32(2166136261)
	const prime32 = uint32(16777619)
	hash := offset32
	for index := 0; index < len(key); index++ {
		hash ^= uint32(key[index])
		hash *= prime32
	}
	return hash % shardCount
}

func maxEntriesPerShard() int { return (maxEntries + shardCount - 1) / shardCount }

// DeviceSessionStore 保存不会跨重启恢复的短期交互授权会话。
type DeviceSessionStore struct {
	mu       sync.Mutex
	sessions map[string]account.AuthSession
}

func NewDeviceSessionStore() *DeviceSessionStore {
	return &DeviceSessionStore{sessions: make(map[string]account.AuthSession)}
}

func (s *DeviceSessionStore) Create(_ context.Context, value account.AuthSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if !now.Before(value.ExpiresAt) {
		return repository.ErrNotFound
	}
	for id, session := range s.sessions {
		if !now.Before(session.ExpiresAt) {
			delete(s.sessions, id)
		}
	}
	if _, exists := s.sessions[value.ID]; exists {
		return repository.ErrConflict
	}
	if len(s.sessions) >= maxDeviceSessions {
		var earliestID string
		var earliestExpiry time.Time
		for id, session := range s.sessions {
			if earliestID == "" || session.ExpiresAt.Before(earliestExpiry) {
				earliestID = id
				earliestExpiry = session.ExpiresAt
			}
		}
		delete(s.sessions, earliestID)
	}
	s.sessions[value.ID] = value
	return nil
}

func (s *DeviceSessionStore) Get(_ context.Context, id string, now time.Time) (account.AuthSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.sessions[id]
	if !ok || !now.Before(value.ExpiresAt) {
		delete(s.sessions, id)
		return account.AuthSession{}, repository.ErrNotFound
	}
	return value, nil
}

func (s *DeviceSessionStore) Update(_ context.Context, value account.AuthSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.sessions[value.ID]
	if !ok || !time.Now().Before(current.ExpiresAt) {
		delete(s.sessions, value.ID)
		return repository.ErrNotFound
	}
	if !current.SameBinding(value) || current.Revision != value.Revision {
		return repository.ErrConflict
	}
	value.Revision++
	s.sessions[value.ID] = value
	return nil
}

func (s *DeviceSessionStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, id)
	return nil
}

// LockStore 提供单实例非阻塞短期锁。
type LockStore struct {
	mu    sync.Mutex
	locks map[string]*lockLease
}

type lockLease struct {
	expires time.Time
}

func NewLockStore() *LockStore { return &LockStore{locks: make(map[string]*lockLease)} }

func (s *LockStore) Acquire(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	if ttl <= 0 {
		return nil, false, errors.New("锁租期必须大于零")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	now := time.Now()
	if current := s.locks[key]; current != nil && current.expires.After(now) {
		return nil, false, nil
	}
	lease := &lockLease{expires: now.Add(ttl)}
	s.locks[key] = lease
	// A delayed release from a previous owner must not remove a new lease.
	release := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.locks[key] == lease {
			delete(s.locks, key)
		}
	}
	timer := time.AfterFunc(ttl, release)
	return func() { timer.Stop(); release() }, true, nil
}
