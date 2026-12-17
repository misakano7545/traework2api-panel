package panel

import (
	"os"
	"os/exec"
	"testing"
)

// TestHeroCreditSummary 首页积分概览卡的纯数据口径：国内按积分、国际按美元额度分别合计，
// 7 日内到期的额度只算 expire_credits（缺失回退余额），到期在 7 天外的不计。
func TestHeroCreditSummary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过纯函数断言")
	}
	raw, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)

	driver := `
const assert = require('assert');
` + extractJSFunc(t, src, "isUSD") + `
` + extractJSFunc(t, src, "heroCreditSummary") + `
const now = Date.parse('2026-12-17T00:00:00Z');
const day = 86400000;
const rows = [
  { realm: 'cn', credits: 100, credits_total: 150, expire: (now + day) / 1000 | 0, expire_credits: 60 },
  { realm: 'cn', credits: 50, credits_total: 50 },
  { realm: 'cn', credits: 30, credits_total: 30, expire: (now + 30 * day) / 1000 | 0, expire_credits: 30 },
  { realm: 'intl', credit_unit: 'usd', limit_usd: 1, used_usd: 0.2 },
];
const s = heroCreditSummary(rows, now);
assert.strictEqual(s.cn.count, 3);
assert.strictEqual(s.cn.rem, 180, '国内积分合计 = 100+50+30');
assert.strictEqual(s.cn.tot, 230);
assert.strictEqual(s.global.count, 1);
assert.ok(Math.abs(s.global.rem - 0.8) < 1e-9, '国际按美元剩余合计');
assert.ok(Math.abs(s.global.tot - 1) < 1e-9);
assert.strictEqual(s.exp7, 60, '7 日内只计 expire_credits，30 天后到期的不计');
assert.strictEqual(s.earliestDays, 1);
const empty = heroCreditSummary([], now);
assert.strictEqual(empty.cn.rem, 0);
assert.strictEqual(empty.earliestDays, null, '空账号池不能报 0 天到期');
const usdOnly = heroCreditSummary([{ realm: 'intl', credit_unit: 'usd', limit_usd: 1, used_usd: 2 }], now);
assert.strictEqual(usdOnly.global.rem, 0, '超支钳 0，不出负数');
`
	out, err := exec.Command(node, "-e", driver).CombinedOutput()
	if err != nil {
		t.Fatalf("node 断言失败: %v\n%s", err, out)
	}
}
