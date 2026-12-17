package panel

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestEventsPageWiring 把「请求事件」页的硬约束钉住。
//
// 这一页与「运行日志」里的请求记录表是**两个视角**（后者是进程内最近 N 条 +
// 时间区间，前者是归档口径的多列大屏），现在与 WorkBuddy 面板同构：合到「运行日志」
// 页下用页签切换（请求事件 / 系统日志）。重构导航、合并页面、或把事件表挪回
// 运行日志时，最容易漏掉的是下面任意一条——漏了不会报错，只会安静地少一个入口
// 或让整页空白，所以在这里静态拦下。
func TestEventsPageWiring(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	h, a := string(html), string(app)

	// 1) 独立视图已并入运行日志页：侧边栏不再有 events 入口，事件表落在
	//    #logPaneEvents、系统日志落在 #logPaneSys（后者默认 hidden）。
	if strings.Contains(h, `data-view="events"`) {
		t.Error(`侧边栏不应再有独立的 events 入口`)
	}
	if !strings.Contains(h, `id="logTabs"`) {
		t.Error(`缺少 id="logTabs" 页签条`)
	}
	if !strings.Contains(h, `data-ltab="events"`) || !strings.Contains(h, `data-ltab="sys"`) {
		t.Error("页签条缺少 events / sys 两个页签按钮")
	}
	if !strings.Contains(h, `id="logPaneEvents"`) || !strings.Contains(h, `id="logPaneSys" hidden`) {
		t.Error("缺少 #logPaneEvents 或 #logPaneSys（后者须默认 hidden）")
	}

	// 2) 路由表：标题与页签懒加载分支都要有，否则 go('logs') 渲染空标题且不取数。
	if !regexp.MustCompile(`TITLES\s*=\s*\{[^}]*logs:\s*'运行日志'`).MatchString(a) {
		t.Error("TITLES 里缺少 logs 的标题")
	}
	if !strings.Contains(a, "if (v === 'logs') loadLogTab();") {
		t.Error("go() 里缺少 logs 的加载分支（loadLogTab）")
	}
	if !strings.Contains(a, "logTab = 'events'") {
		t.Error("logTab 默认值应为 events")
	}

	// 3) 运行日志视图必须默认 hidden：面板靠 go() 逐个切换 hidden，漏了这个属性
	//    会让日志页在首屏与账号池同时可见。
	section := regexp.MustCompile(`(?s)<section[^>]*id="view-logs"[^>]*>`).FindString(h)
	if section == "" {
		t.Fatal("没匹配到 view-logs 的 <section> 开标签")
	}
	if !strings.Contains(section, "hidden") {
		t.Errorf("view-logs 缺少 hidden 属性: %s", section)
	}

	// 4) 表格列数必须与初始空态的 colspan 一致。列数是手写的，改列不改 colspan
	//    会让「暂无数据」只占半行，看起来像渲染坏了。
	thead := regexp.MustCompile(`(?s)<table class="event-table">.*?</thead>`).FindString(h)
	if thead == "" {
		t.Fatal("没扫到 event-table 的表头，正则可能失效")
	}
	// 用 <th 而非 <th> 计数：表头里每条 <th 都带 style 属性，且这样不会把 <thead> 自身算进去。
	thCount := len(regexp.MustCompile(`<th[\s>]`).FindAllString(thead, -1))
	colspan := regexp.MustCompile(`id="eventTableBody">\s*<tr><td colspan="(\d+)"`).FindStringSubmatch(h)
	if len(colspan) != 2 {
		t.Fatal("没扫到 eventTableBody 的初始 colspan")
	}
	if colspan[1] != strconv.Itoa(thCount) {
		t.Errorf("表头 %d 列，但初始空态 colspan=%s", thCount, colspan[1])
	}
}
