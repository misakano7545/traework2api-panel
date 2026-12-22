package upstream

import (
	"encoding/json"
	"strings"
)

// av3ArgSlot 一个工具参数 key 的累计槽（移植 Python _merge_tool_args）：
// 字符串按「累计快照或增量」合并，非字符串取最后一个原始值。
type av3ArgSlot struct {
	s      string
	raw    any
	hasRaw bool
	isStr  bool
}

// av3MergeToolArgs 把 create_agent_task tool_call 的参数片段合并成一个 JSON 对象。
func av3MergeToolArgs(fragments []any) map[string]any {
	acc := map[string]*av3ArgSlot{}
	order := make([]string, 0, 8)
	for _, frag := range fragments {
		var obj map[string]any
		switch v := frag.(type) {
		case map[string]any:
			obj = v
		case string:
			var parsed any
			if json.Unmarshal([]byte(v), &parsed) == nil {
				if m, ok := parsed.(map[string]any); ok {
					obj = m
				}
			}
		}
		if obj == nil {
			continue
		}
		for key, val := range obj {
			slot, ok := acc[key]
			if !ok {
				slot = &av3ArgSlot{}
				acc[key] = slot
				order = append(order, key)
			}
			if s, ok := val.(string); ok {
				if s == "" {
					// 合法空串值：无非空串/非字符串值时保留 key（避免必填参数丢失）。
					if !slot.isStr && !slot.hasRaw {
						slot.isStr = true
					}
					continue
				}
				slot.isStr = true
				if slot.s != "" && strings.HasPrefix(s, slot.s) {
					slot.s = s
				} else {
					slot.s += s
				}
			} else if val != nil {
				slot.raw = val
				slot.hasRaw = true
				slot.isStr = false
			}
		}
	}
	if len(order) == 0 {
		// 没有任何 dict 片段解析成功：最后一个合法 JSON dict 胜出。
		for i := len(fragments) - 1; i >= 0; i-- {
			switch v := fragments[i].(type) {
			case map[string]any:
				return v
			case string:
				var parsed any
				if json.Unmarshal([]byte(v), &parsed) == nil {
					if m, ok := parsed.(map[string]any); ok {
						return m
					}
				}
			}
		}
		return map[string]any{}
	}
	out := make(map[string]any, len(order))
	for _, key := range order {
		slot := acc[key]
		if slot.isStr {
			out[key] = slot.s
		} else if slot.hasRaw {
			out[key] = slot.raw
		}
	}
	return out
}

// av3UnwrapToolCall 拆 run_mcp{"server_name","tool_name","args"} → (真实工具名, 真实参数)。
// allowed 为空表示不做 client_ 前缀歧义消解（同 Python allowed_names=None）。
func av3UnwrapToolCall(toolName string, argsObj map[string]any, allowed map[string]bool) (string, map[string]any) {
	name := strings.TrimSpace(toolName)
	if name == "run_mcp" && argsObj != nil {
		inner := argsObj["tool_name"]
		if agentV3Str(inner) == "" {
			inner = argsObj["name"]
		}
		if agentV3Str(inner) != "" {
			innerName := strings.TrimSpace(agentV3Str(inner))
			if len(allowed) > 0 && !allowed[innerName] && strings.HasPrefix(innerName, "client_") && allowed[innerName[len("client_"):]] {
				innerName = innerName[len("client_"):]
			}
			args := argsObj["args"]
			if args == nil {
				args = argsObj["arguments"]
			}
			if s, ok := args.(string); ok {
				if strings.TrimSpace(s) == "" {
					args = map[string]any{} // 无参 run_mcp：空串不得注入多余 arguments 字段
				} else {
					var parsed any
					if json.Unmarshal([]byte(s), &parsed) == nil {
						args = parsed
					} else {
						args = map[string]any{"arguments": s}
					}
				}
			}
			am, ok := args.(map[string]any)
			if !ok {
				am = map[string]any{}
			}
			return innerName, am
		}
	}
	if argsObj == nil {
		argsObj = map[string]any{}
	}
	return name, argsObj
}
