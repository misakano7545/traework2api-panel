package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 配置项「生效方式」徽标的真值来自后端，不是前端自己。
//
// 2026-12-09 复审：cefd238 的断言拿前端 CFG_RESTART 常量自己算一遍再跟自己比（自证），
// 所以 session_sticky_ttl → session_sticky.idle_ttl 这种错标永远发现不了——表单那个
// 输入框写的是 session_sticky.ttl（CFG_MAP），后端 RestartFields 里根本没有 ttl，
// 它由 sess.Apply 热改；而面板压根没有 idle_ttl 的输入框。结果是该字段永远显示
// 「需重启」，tooltip 还指着一个不存在的字段。
//
// 这里改成跟 cmd/server/config.go 的 RestartFields 逐键对照：
//   - 前端 CFG_RESTART 的每个键必须真的出现在后端 RestartFields 里；
//   - 每个表单字段是否标「需重启」，由它 CFG_MAP 指向的配置路径是否出现在
//     RestartFields 决定（schedule.balance_refresh 是后端聚合键，覆盖两个字段）；
//   - 51 个字段里 13 冷 / 38 热，session_sticky_ttl 必须立即生效。
func TestConfigEffectBadgesMatchBackend(t *testing.T) {
	src, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatalf("读 app.js: %v", err)
	}
	js := string(src)

	cfgMap := parseCFGMap(t)
	cfgRestart := parseCFGRestart(t)
	coldKeys := backendRestartKeys(t)

	if len(cfgMap) != 51 {
		t.Fatalf("CFG_MAP 应有 51 个字段，实际 %d（表单/映射改动后请同步本测试）", len(cfgMap))
	}

	// 1) CFG_RESTART 里的键必须是后端真实存在的冷键。
	for name, key := range cfgRestart {
		if !coldKeys[key] {
			t.Errorf("CFG_RESTART[%s] = %q，但 cmd/server RestartFields 里没有这个键"+
				"（面板在提示一个后端不会返回的重启项）", name, key)
		}
	}

	// 2) 每个字段的徽标必须与它实际写入的配置路径一致。
	cold := 0
	for name, path := range cfgMap {
		dotted := strings.Join(path, ".")
		wantKey := ""
		for k := range coldKeys {
			if (dotted == k || strings.HasPrefix(dotted, k)) && len(k) > len(wantKey) {
				wantKey = k // 取最长匹配：host_discovery_hours 不能被 host_discovery 截胡
			}
		}
		gotKey := cfgRestart[name]
		if wantKey == "" && gotKey != "" {
			t.Errorf("%s 写 %s（后端不在 RestartFields，属热改），前端却标了「需重启」（键 %q）",
				name, dotted, gotKey)
		}
		if wantKey != "" && gotKey == "" {
			t.Errorf("%s 写 %s（后端 RestartFields 列在 %s），前端却标了「立即生效」",
				name, dotted, wantKey)
		}
		if wantKey != "" && gotKey != "" && wantKey != gotKey {
			t.Errorf("%s 的重启键对不上：前端 %q，后端 %q", name, gotKey, wantKey)
		}
		if wantKey != "" {
			cold++
		}
	}
	if cold != 13 {
		t.Errorf("需重启字段应为 13 个，实际 %d", cold)
	}
	if 51-cold != 38 {
		t.Errorf("立即生效字段应为 38 个，实际 %d", 51-cold)
	}
	if _, ok := cfgRestart["session_sticky_ttl"]; ok {
		t.Error("session_sticky_ttl 又被标成「需重启」了：它写的是 session_sticky.ttl，" +
			"由 sess.Apply 热改；标冷会让人重启一个根本不用重启的进程")
	}
	if !strings.Contains(js, "const CFG_RESTART = {") {
		t.Error("CFG_RESTART 不见了？")
	}
}

// 3.2 渲染面：用真实 index.html 的 cfgForm + 真实 markConfigEffects 跑一遍，
// 拿后端真值检查每一个徽标文案与 tooltip。
func TestConfigEffectBadgesRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("无 node，跳过徽标渲染断言")
	}
	out, err := exec.Command(node, filepath.Join("testdata", "config_badge_driver.js"), ".").CombinedOutput()
	if err != nil {
		t.Fatalf("徽标驱动失败: %v\n%s", err, out)
	}
	var badges map[string]struct {
		Text  string `json:"text"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(out, &badges); err != nil {
		t.Fatalf("徽标驱动输出不是 JSON: %v\n%s", err, out)
	}

	cfgMap := parseCFGMap(t)
	coldKeys := backendRestartKeys(t)
	cold := 0
	for name, path := range cfgMap {
		b, ok := badges[name]
		if !ok {
			t.Errorf("%s 没有徽标输出（表单里找不到？）", name)
			continue
		}
		dotted := strings.Join(path, ".")
		wantKey := ""
		for k := range coldKeys {
			if (dotted == k || strings.HasPrefix(dotted, k)) && len(k) > len(wantKey) {
				wantKey = k // 取最长匹配：host_discovery_hours 不能被 host_discovery 截胡
			}
		}
		wantText := "立即生效"
		if wantKey != "" {
			wantText = "需重启"
			cold++
		}
		if b.Text != wantText {
			t.Errorf("%s（写 %s）徽标应为 %q，渲染成了 %q", name, dotted, wantText, b.Text)
		}
		if wantKey != "" && !strings.Contains(b.Title, wantKey) {
			t.Errorf("%s 的 tooltip 没指向后端键 %q：%q", name, wantKey, b.Title)
		}
		if wantKey == "" && strings.Contains(b.Title, "idle_ttl") {
			t.Errorf("%s 的 tooltip 指向了面板上不存在的 idle_ttl：%q", name, b.Title)
		}
	}
	if cold != 13 {
		t.Errorf("渲染口径下需重启字段应为 13 个，实际 %d", cold)
	}
	b := badges["session_sticky_ttl"]
	if b.Text != "立即生效" {
		t.Errorf("三处口径必须一致：session_sticky_ttl 写 session_sticky.ttl 是热改，应显示「立即生效」，实际 %q（title=%q）", b.Text, b.Title)
	}
}

// parseCFGMap 解析 const CFG_MAP = { name: ['a','b'], ... }。
func parseCFGMap(t *testing.T) map[string][]string {
	t.Helper()
	js := readAppJS(t)
	body := block(t, js, "const CFG_MAP = {", "\n};")
	out := map[string][]string{}
	re := regexp.MustCompile(`([a-z_0-9]+):\s*\[([^\]]*)\]`)
	for _, m := range re.FindAllStringSubmatch(stripJSComments(body), -1) {
		var path []string
		for _, p := range strings.Split(m[2], ",") {
			p = strings.Trim(strings.TrimSpace(p), `'"`)
			if p != "" {
				path = append(path, p)
			}
		}
		out[m[1]] = path
	}
	return out
}

// parseCFGRestart 解析 const CFG_RESTART = { name: 'backend.key', ... }。
func parseCFGRestart(t *testing.T) map[string]string {
	t.Helper()
	js := readAppJS(t)
	body := block(t, js, "const CFG_RESTART = {", "\n};")
	out := map[string]string{}
	re := regexp.MustCompile(`([a-z_0-9]+):\s*'([^']*)'`)
	for _, m := range re.FindAllStringSubmatch(stripJSComments(body), -1) {
		out[m[1]] = m[2]
	}
	return out
}

// backendRestartKeys 从 cmd/server/config.go 的 RestartFields 抽出真正会报的重启键。
func backendRestartKeys(t *testing.T) map[string]bool {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "cmd", "server", "config.go"))
	if err != nil {
		t.Fatalf("读 config.go: %v", err)
	}
	body := block(t, string(src), "func RestartFields(", "\n}\n")
	out := map[string]bool{}
	re := regexp.MustCompile(`append\(out,\s*"([^"]+)"\)`)
	for _, m := range re.FindAllStringSubmatch(body, -1) {
		out[m[1]] = true
	}
	if len(out) < 10 {
		t.Fatalf("只从 RestartFields 解析出 %d 个键，正则可能失效", len(out))
	}
	return out
}

func readAppJS(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatalf("读 app.js: %v", err)
	}
	return string(b)
}

// block 截取 [start, end) 之间的源码；找不到就 Fatal（防止正则失效后静默空跑）。
func block(t *testing.T, src, start, end string) string {
	t.Helper()
	i := strings.Index(src, start)
	if i < 0 {
		t.Fatalf("源码里找不到 %q", start)
	}
	rest := src[i:]
	j := strings.Index(rest[len(start):], end)
	if j < 0 {
		t.Fatalf("源码里找不到 %q 的结尾 %q", start, end)
	}
	return rest[:len(start)+j]
}

func stripJSComments(s string) string {
	re := regexp.MustCompile(`(?m)//[^\n]*`)
	return re.ReplaceAllString(s, "")
}
