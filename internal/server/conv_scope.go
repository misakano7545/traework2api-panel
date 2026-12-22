package server

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"time"

	"traework2api/internal/session"
)

// ugUUIDForScope 生成随机 UUIDv4 字符串（M4 缺口①：AccountUID 为空时禁止用空 scope
// 派生全局共享的 conversation_id，退化为随机 UUID）。
func ugUUIDForScope() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 极端兜底：用时间纳秒填充，绝不返回全零串（会撞成同一 scope）。
		n := uint64(time.Now().UnixNano())
		for i := 0; i < 8; i++ {
			b[i] = byte(n >> uint(8*i))
			b[8+i] = byte(uint64(os.Getpid()) >> uint(8*i))
		}
	}
	b[6] = (b[6] & 0x0F) | 0x40
	b[8] = (b[8] & 0x3F) | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// rotateT2Salt 在 T2 撞 4011 时按 CAS 轮换该 (账号, 显式会话键) 的盐（M4 缺口①）。
// 只用 CAS 的 observedEpoch，绝不「读后写」；无显式会话键的请求不写全局盐表，
// 避免一次性 reqID 污染有界表并驱逐活跃长会话（复审 P0/P1）。
func (h *Handler) rotateT2Salt(uid, sessKey string, epoch uint32) {
	if h.salts == nil || uid == "" {
		return
	}
	clientKey := sessKey
	if clientKey == "" || session.IsDerived(clientKey) {
		return // 无显式会话键：盐只在请求内本地使用，不落全局表
	}
	h.salts.Rotate(uid, clientKey, epoch)
}
