# 版本发布

不跟上游 `1.x`。发版是打时间标签并推送，工作流看到 `v*` 才创建 Release。

> 改 `internal/pool` 排队相关代码前先读 README「有界排队（`pool.queue_cap` /
> `pool.queue_wait` / `pool.queue_per_model`）」小节：默认**全局单队列严格 FIFO**，
> 队列非空时新请求一律排队（可能牺牲空闲模型的容量）；`queue_per_model=true` 时
> 改为**每模型一条车道**（各自 FIFO，消除 head-of-line blocking，容量闸不放松）。
> `queue_cap` 的触发条件始终是「队列人数」而不是全池在途数。可选的
> `queue_lane_cap`（缺省 0 = 不限）给单条模型车道单独封顶：只拦**新的**等待者，
> 热改调小不驱逐已排队者，与 `queue_cap` 是「与」关系。

版本号是上海时间，形如 `v2026.9.26.711`：

- `2026.9.26` 是日期，月和日不补零
- `711` 是 7:11，时不补零、分两位、不带秒
- 标签、Release、二进制用同一个号；二进制里不带 `v`，面板会自己加
- 不要打 `v1.x` 标签，也不要手改 `appVersion`

```bash
# 注意：本机（Windows / git-bash）没有 tzdata，`TZ=Asia/Shanghai date` 会**静默回落 UTC**，
# 打出来的标签整整早 8 小时。用显式加 8 小时，兼容有无 tzdata 两种环境：
VERSION=$(TZ=Asia/Shanghai date +%Y.%-m.%-d.%-H%M)
[ "$(TZ=UTC date +%H)" = "$(TZ=Asia/Shanghai date +%H)" ] && VERSION=$(date -u -d '+8 hours' +%Y.%-m.%-d.%-H%M)
git tag "v$VERSION"
git push origin "v$VERSION"
```

本地构建不注入，面板显示 `dev`。同一分钟再发才会撞号。
