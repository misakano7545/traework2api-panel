// outbound_body.go 出站报文构造（从 chatCompletions 里抽出来，供换区重建复用）。
//
// 为什么必须抽成函数：跨区回退时**不能**在上一次出站结果上继续改——那一份里已经写进了
// 上一个地区的 config_name / 槽位 / 通道 / Max 变体，有的字段是地区相关的（intl 槽位、
// 通道名），叠加会带着上一个地区的痕迹发出去。唯一正确的做法是每次从**入站原始 body**
// 重新构造，只替换「地区 + 模型」这两个输入。

package server

import (
	"traework2api/internal/auth"
	"traework2api/internal/session"
	"traework2api/internal/upstream"
)

// outboundSpec 一次出站报文的决策输入。
type outboundSpec struct {
	realm      string // 出口地区（cn / intl）
	configName string // 上游 config_name（mapModel 解析后的裸名）
	maxOn      bool   // 是否开 Max 上下文
}

// buildOutboundBody 从入站原始 body 构造出站报文；maxApplied 表示确实换成了 __max 变体。
func (h *Handler) buildOutboundBody(orig []byte, spec outboundSpec, sessKey string) (body []byte, maxApplied bool) {
	body = setModelInBody(orig, spec.configName, h.modelPickOnly(spec.realm, spec.configName))
	// 会话归因：把（派生或显式）会话键写进上游 session_id，让上游 prompt 缓存
	// 按同一桶命中。客户端已带则一律不动（它比我们猜得准）。
	body = session.InjectSessionID(body, sessKey)
	body = h.applyPrompt(body)
	// 国际版：没开档位的模型走租户槽位（config_name=槽位 + model=具体模型）。
	if route, ok := upstream.IntlSlotRoute(spec.configName); ok && spec.realm == auth.RealmIntl {
		body = setSlotInBody(body, route)
	}
	// 出站通道跟着模型走：网页端那批（gemini-3.1-pro / minimax-m2.7 / kimi-k2.5 …）在
	// solo_coder 通道，发在 Work 通道会被判 4001。
	if fn := h.modelFunction(spec.realm, spec.configName); fn != "" {
		body = setFunctionInBody(body, fn)
	}
	// Max 上下文：没有更大窗口的模型如实忽略（见 chatCompletions 的说明）。
	if spec.maxOn {
		if v := h.modelMaxVariant(spec.realm, spec.configName); v != "" {
			body = setModelNameInBody(body, v)
			// Max 只在部分面上被声明（chat_v3 20/20 更大；solo_work_lite 0/12）。
			body = setFunctionInBody(body, h.maxFunction())
			return body, true
		}
	}
	return body, false
}

// modelBlockedByPlan 入口闸门：订阅专享模型 + 该地区全是 Free 号 → 直接拒。
// 例外：走国际版槽位旁路的模型（gpt-6-sol / gpt-6-luna）——目录里的 identity_list 只描述
// 「直调这个模型名」那条路，槽位里挂的是 openai/gpt-5.6-sol|luna，Free 号实测能出正文。
//
// 注意这里有网络：realmHasPaidAccount 会对每个号问一次 pay_status（进程内缓存，
// 一生最多一次）。所以它只用于入站请求的入口判断，**不能**用于回退候选过滤
// ——回退路径必须离线（见 fallbackBlockedByPlan）。
func (h *Handler) modelBlockedByPlan(realm, model string) bool {
	_, slotRouted := upstream.IntlSlotRoute(model)
	return h.modelPaidOnly(realm, model) &&
		!h.realmHasPaidAccount(realm) &&
		!(slotRouted && realm == auth.RealmIntl)
}

// fallbackBlockedByPlan 回退候选的预过滤：只用内存里的目录/学习记录（modelPaidOnly），
// 不查账号付费身份（pay_status 要走网络）。目录说这个模型是订阅专享且无槽位旁路 →
// 这步跳过。代价是「目标区其实有付费号」时也少试一次，但回退本来就是异常路径的
// 补救，宁可不发，也不能在回退途中引入额外的联网与账单副作用。
func (h *Handler) fallbackBlockedByPlan(realm, model string) bool {
	_, slotRouted := upstream.IntlSlotRoute(model)
	return h.modelPaidOnly(realm, model) && !(slotRouted && realm == auth.RealmIntl)
}
