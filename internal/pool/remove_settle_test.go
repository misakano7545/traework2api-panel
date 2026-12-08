package pool

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// ── Remove 主动结清在途名额 ─────────────────────────────────────────────
//
// 旧实现 Remove 只删 byUID，p.total 等迟到的 ReleaseLease 才减：调用方删号后
// 把 lease 丢掉，全池名额就永久残留（池被幽灵在途慢慢堵死）。
//
// 两面覆盖：
//   - 该拦的拦住：删号后迟到的 Release 不能再减一次（不出现负数），
//     也不能把没删账号的在途算到别人头上。
//   - 不该拦的放行：删号腾出的名额必须立刻可用（新号能拿到），排队者被唤醒。

func settlePool(t *testing.T, uids ...string) *Pool {
	t.Helper()
	p := New("")
	for _, uid := range uids {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at-" + uid})
		p.SetCredits(uid, 1000)
	}
	fixedPick(t, p)
	return p
}

func mustAcquireSticky(t *testing.T, p *Pool, uid, model string) *Lease {
	t.Helper()
	res, err := p.AcquireLease(context.Background(), AcquireRequest{Sticky: uid, Model: model})
	if err != nil {
		t.Fatalf("取号 %s/%s 失败: %v", uid, model, err)
	}
	if res.Auth.UID != uid {
		t.Fatalf("粘性取号应拿到 %s，实得 %s", uid, res.Auth.UID)
	}
	return res.Lease
}

func TestRemoveSettlesInFlight(t *testing.T) {
	p := settlePool(t, "u1")
	p.ApplyLimits(Limits{MaxInFlight: 2, GlobalMaxInFlight: 4})
	l1 := mustAcquireSticky(t, p, "u1", "m1")
	l2 := mustAcquireSticky(t, p, "u1", "m2")
	if n := p.TotalInFlight(); n != 2 {
		t.Fatalf("前置：应有两个在途，got %d", n)
	}
	if _, ok, err := p.Remove("u1"); !ok || err != nil {
		t.Fatal("Remove u1 应成功")
	}
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("Remove 后应主动结清全池在途，got %d", n)
	}
	// 该账号的模型维度计数也必须结清（entry 已 detach，留着只会让指标虚高）。
	if len(l1.e.modelInFlight) != 0 || len(l2.e.modelInFlight) != 0 {
		t.Fatalf("Remove 后模型在途未清空: %v / %v", l1.e.modelInFlight, l2.e.modelInFlight)
	}
	// 迟到的 Release 必须 no-op：重复释放也不能把计数减成负数。
	p.ReleaseLease(l1)
	p.ReleaseLease(l1)
	p.ReleaseLease(l2)
	p.ReleaseLease(l2)
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("重复 Release 后不应出现负数/残留，got %d", n)
	}
}

func TestRemoveOnlySettlesRemovedAccount(t *testing.T) {
	p := settlePool(t, "u1", "u2")
	p.ApplyLimits(Limits{MaxInFlight: 2, GlobalMaxInFlight: 4})
	l1 := mustAcquireSticky(t, p, "u1", "m1")
	l2 := mustAcquireSticky(t, p, "u2", "m1")
	if n := p.TotalInFlight(); n != 2 {
		t.Fatalf("前置：应有两个在途，got %d", n)
	}
	if _, ok, err := p.Remove("u1"); !ok || err != nil {
		t.Fatal("Remove u1 应成功")
	}
	// 不该拦的别乱减：u2 的在途仍然存在，全池计数应为 1。
	if n := p.TotalInFlight(); n != 1 {
		t.Fatalf("删 u1 不应结清 u2 的在途，got %d", n)
	}
	if got := p.ModelInFlight("u2", "m1"); got != 1 {
		t.Fatalf("u2 模型在途应保留 1，got %d", got)
	}
	p.ReleaseLease(l2)
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("释放 u2 后应归零，got %d", n)
	}
	p.ReleaseLease(l1) // u1 已 detach，这里是 no-op
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("u1 迟到的 Release 不应减成负数，got %d", n)
	}
}

func TestRemoveFreesSlotForNewAccount(t *testing.T) {
	p := settlePool(t, "u1")
	p.ApplyLimits(Limits{MaxInFlight: 1, GlobalMaxInFlight: 1})
	held := mustAcquireSticky(t, p, "u1", "m1")
	if n := p.TotalInFlight(); n != 1 {
		t.Fatalf("前置：应有一个在途，got %d", n)
	}
	// 名额被在途占满时，新号也拿不到（这是反面的前提）。
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at-u2"})
	p.SetCredits("u2", 1000)
	if _, err := p.AcquireLease(context.Background(), AcquireRequest{Model: "m1"}); err == nil {
		t.Fatal("名额被占满时不该发出第二个租约")
	}
	// 删掉占着名额的号：不 Release 也应当释放容量。
	if _, ok, err := p.Remove("u1"); !ok || err != nil {
		t.Fatal("Remove u1 应成功")
	}
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("Remove 后全池在途应归零，got %d", n)
	}
	got := mustAcquireSticky(t, p, "u2", "m1")
	if n := p.TotalInFlight(); n != 1 {
		t.Fatalf("新号应拿到名额，在途 got %d", n)
	}
	p.ReleaseLease(got)
	p.ReleaseLease(held) // 迟到释放是 no-op
	if n := p.TotalInFlight(); n != 0 {
		t.Fatalf("最终应归零，got %d", n)
	}
}

// TestRemoveReleaseRaceKeepsInFlightInvariants —— 不变量：并发 Remove / ReleaseLease /
// AcquireLease 交错时，全池在途计数既不会减穿（负值 = 同一名额被结清两次），
// 也不会超过「同时在手的租约数」；收尾后必须归零，且不残留排队者。
//
// 为什么用计数不变量而不是 -race：仓库在 Windows 上跑不了 -race（任务书约束），
// 而这里要防的正是「detach 结清 + 迟到的 Release 再减一次」这类重复计数，
// 它必然表现为 total 变负或超过租约数——高并发 + 不变量断言能抓到。
//
// 两种排队模式都跑：关闭 = 历史全局单队列，开启 = 按模型分道（新增路径）。
func TestRemoveReleaseRaceKeepsInFlightInvariants(t *testing.T) {
	for _, perModel := range []bool{false, true} {
		t.Run(fmt.Sprintf("queue_per_model=%v", perModel), func(t *testing.T) {
			const (
				workers = 16
				iters   = 12
				maxHold = workers // 每个 worker 同一时刻最多持 1 个租约
			)
			p := New("")
			fixedPick(t, p)
			uids := []string{"u0", "u1", "u2", "u3"}
			for _, u := range uids {
				p.Add(&auth.Auth{UID: u, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
				p.SetCredits(u, 1000)
			}
			p.SetQueuePerModel(perModel)
			p.ApplyLimits(Limits{ModelMaxInFlight: 1, QueueCap: 64, QueueWait: 50 * time.Millisecond})

			var (
				badMu sync.Mutex
				bad   string // 首个不变量违反的描述（goroutine 里不能用 t.Fatalf）
			)
			flagBad := func(format string, args ...any) {
				badMu.Lock()
				if bad == "" {
					bad = fmt.Sprintf(format, args...)
				}
				badMu.Unlock()
			}

			stop := make(chan struct{})
			var workersWG, auxWG sync.WaitGroup

			// 采样者：只读不变量，不参与竞争；命中即退出。
			auxWG.Add(1)
			go func() {
				defer auxWG.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					if n := p.TotalInFlight(); n < 0 || n > maxHold {
						flagBad("全池在途越界: %d（应在 [0,%d]）", n, maxHold)
						return
					}
					for _, u := range uids {
						for _, m := range []string{"m1", "m2"} {
							if n := p.ModelInFlight(u, m); n < 0 || n > 1 {
								flagBad("%s/%s 在途越界: %d（单号×单模型上限 1）", u, m, n)
								return
							}
						}
					}
					time.Sleep(200 * time.Microsecond)
				}
			}()

			// 删号者：反复 Remove + 重新 Add，制造「删号与在途租约同时存在」的窗口。
			auxWG.Add(1)
			go func() {
				defer auxWG.Done()
				victim := uids[0]
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					p.Remove(victim)
					p.Add(&auth.Auth{UID: victim, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
					p.SetCredits(victim, 1000)
					if i%8 == 7 {
						time.Sleep(time.Millisecond) // 给 worker 留出「拿到旧 entry 租约」的窗口
					}
				}
			}()

			for w := 0; w < workers; w++ {
				workersWG.Add(1)
				go func(w int) {
					defer workersWG.Done()
					for i := 0; i < iters; i++ {
						model := "m1"
						if (w+i)%2 == 1 {
							model = "m2"
						}
						ctx, cancel := context.WithTimeout(context.Background(),
							p.Limits().QueueWait)
						res, err := p.AcquireLease(ctx, AcquireRequest{
							Model:  model,
							Sticky: uids[(w+i)%len(uids)],
						})
						cancel()
						if err == nil {
							p.ReleaseLease(res.Lease)
						}
						// 双释放必须无害（幂等）：重复 Release 不得把计数减穿。
						p.ReleaseLease(nil)
					}
				}(w)
			}

			// worker 全部结束后再停采样者与删号者（它们只认 stop，不能并进同一个 WaitGroup）。
			finished := make(chan struct{})
			go func() {
				workersWG.Wait()
				close(finished)
			}()
			select {
			case <-finished:
			case <-time.After(30 * time.Second):
				close(stop)
				t.Fatal("并发用例超时（可能有等待者没被唤醒）")
			}
			close(stop)
			auxWG.Wait()

			badMu.Lock()
			msg := bad
			badMu.Unlock()
			if msg != "" {
				t.Fatal(msg)
			}
			waitFor(t, 3*time.Second, func() bool {
				return p.TotalInFlight() == 0 && p.Waiters() == 0
			})
			for _, u := range uids {
				for _, m := range []string{"m1", "m2"} {
					if n := p.ModelInFlight(u, m); n != 0 {
						t.Fatalf("收尾后 %s/%s 仍残留 %d 个在途", u, m, n)
					}
				}
			}
		})
	}
}
