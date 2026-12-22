package upstream

import (
	"sync"
	"time"
)

// ConvSaltStore 是 T2 conversation_id 的 (AccountUID, ClientKey) 级盐存储（M4 缺口①）。
//
// 根因（trae2api-hub #39 / dsh-our-free-model #1400）：conversation_id 强绑定创建它的
// 账号；跨号复用同一 ID 必吃 4011 并级联全池冷却。因此派生 scope 必须含 AccountUID+Salt：
// 换号 → 换 ID（天然不复用）；同号撞 4011 时 Rotate 换盐，立刻得到新 conversation_id。
//
// 内存有界（cap 10000）+ TTL（2h，惰性清理）；启动时混入进程级随机 bootSalt，
// 重启后自动避开陈旧会话。零持久化。
type ConvSaltStore struct {
	mu       sync.Mutex
	bootSalt string
	entries  map[string]*convSaltEntry
	cap      int
	ttl      time.Duration
	now      func() time.Time
}

type convSaltEntry struct {
	salt   string
	epoch  uint32
	usedAt time.Time
}

// NewConvSaltStore 创建一份盐存储（handler 启动时建一次）。
func NewConvSaltStore() *ConvSaltStore {
	return &ConvSaltStore{
		bootSalt: ugRandHex(8),
		entries:  make(map[string]*convSaltEntry),
		cap:      10000,
		ttl:      2 * time.Hour,
		now:      time.Now,
	}
}

func convSaltKey(accountUID, clientKey string) string {
	return accountUID + "\x00" + clientKey
}

// Get 返回 (accountUID, clientKey) 的当前盐与 epoch；不存在则创建 epoch=0 的条目。
func (s *ConvSaltStore) Get(accountUID, clientKey string) (salt string, epoch uint32) {
	if s == nil {
		return "", 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.pruneLocked(now)
	k := convSaltKey(accountUID, clientKey)
	e := s.entries[k]
	if e == nil {
		e = &convSaltEntry{salt: s.bootSalt + "-" + ugRandHex(8)}
		s.entries[k] = e
	}
	e.usedAt = now
	return e.salt, e.epoch
}

// Rotate 是 CAS 轮换：仅当当前 epoch == expectedEpoch 时才推进 epoch+1 并生成新盐，
// 防止并发同会话重复连翻。
func (s *ConvSaltStore) Rotate(accountUID, clientKey string, expectedEpoch uint32) (newSalt string, newEpoch uint32, rotated bool) {
	if s == nil {
		return "", 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.pruneLocked(now)
	k := convSaltKey(accountUID, clientKey)
	e := s.entries[k]
	if e == nil {
		e = &convSaltEntry{salt: s.bootSalt + "-" + ugRandHex(8), epoch: expectedEpoch}
		s.entries[k] = e
	}
	if e.epoch != expectedEpoch {
		return e.salt, e.epoch, false
	}
	e.epoch++
	e.salt = s.bootSalt + "-" + ugRandHex(8)
	e.usedAt = now
	return e.salt, e.epoch, true
}

// pruneLocked 惰性清理过期条目；超过 cap 时先清过期，仍超则整表重置（最坏重来，安全）。
func (s *ConvSaltStore) pruneLocked(now time.Time) {
	for k, e := range s.entries {
		if now.Sub(e.usedAt) > s.ttl {
			delete(s.entries, k)
		}
	}
	if len(s.entries) >= s.cap {
		s.entries = make(map[string]*convSaltEntry)
	}
}
