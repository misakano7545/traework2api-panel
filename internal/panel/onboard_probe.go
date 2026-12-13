// onboard_probe.go 添加账号后的最小可用性自检（2026-12-13）。
//
// 背景：SOLO 的 X-Device-Id 有合法域（十进制 <= 2^52-2），越界/32hex 会被上游
// 回 4011（文案仍是 rate limit）。新加的号如果设备号不对，面板状态会全绿、
// 只有请求不断 429，很难第一时间发现。这里在登录/导入完成后异步发一次
// max_tokens=8 的请求：只做判定与留痕，不阻塞登录响应，也不改登录结果。
package panel

import (
	"bufio"
	"fmt"
	"log"
	"strings"

	"traework2api/internal/auth"
	"traework2api/internal/upstream"
)

// probeOnboarding 用一次最小请求确认新账号在 SOLO 上真的可用。
// 异步调用；任何失败都只写日志，不影响账号落盘与入池。
func (p *Panel) probeOnboarding(a *auth.Auth) {
	defer func() { _ = recover() }()
	if p.cfg.Upstream == nil || a == nil {
		return
	}
	// 快照：登录后池里的 Auth 会被刷新链路改写，探针只读这份拷贝。
	snap := &auth.Auth{
		AccessToken: a.JWT(),
		UID:         a.UID,
		Domain:      a.Domain,
		ApiHost:     a.ApiHost,
		DeviceID:    a.DeviceIDValue(),
		MachineID:   a.MachineID,
	}
	model := upstream.DefaultConfigName
	body := []byte(fmt.Sprintf(
		`{"model":%q,"config_name":%q,"messages":[{"role":"user","content":"ping"}],"max_tokens":8}`,
		model, model))
	rc, status, respBody, err := p.cfg.Upstream.ChatStream(snap, body)
	if err != nil {
		log.Printf("panel: onboard probe uid=%s err=%v", snap.UID, err)
		return
	}
	if respBody != nil {
		log.Printf("panel: onboard probe uid=%s status=%d body=%s", snap.UID, status, clipLog(string(respBody), 200))
		return
	}
	defer rc.Close()
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, `"code":4011`) {
			log.Printf("panel: onboard probe uid=%s → 4011 拒绝（设备号或账号被上游限制，先别放量）", snap.UID)
			return
		}
		if strings.Contains(line, "event:metadata") || strings.Contains(line, "event:output") {
			log.Printf("panel: onboard probe uid=%s → ok", snap.UID)
			return
		}
	}
	log.Printf("panel: onboard probe uid=%s → 没有可识别的帧", snap.UID)
}

func clipLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
