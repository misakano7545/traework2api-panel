// fingerprint.go 指纹诊断（只读，2026-12-04）。
//
// 为什么需要这个端点：面板上只有 device_seed 一个旋钮，名字看起来像「换指纹」，
// 但对 SOLO 主链路完全无效——
//
//	SOLO 出站头 X-Device-Id / X-Machine-Id 取自 auth.Auth.DeviceID/MachineID，
//	那是**登录时固化的值**，代码里没有任何轮换入口（换它也等于换一个不存在的账号）；
//	DeviceSeed 只参与 UgHeaders（签到/积分那一族）的派生。
//
// 于是「那个号是不是被封了」和「我们发的指纹是不是同一个」这两个问题，靠面板是
// 看不出来的。这个端点把两条链路各自**实际会发什么**摊开，供人分辨：
//   - 若某号的 machineId/deviceId 与别的号相同（历史导入/复制粘贴的包），
//     服务端看到的就是同一台设备在跑多个账号 —— 这通常才是「重登拿回 token 却不
//     能用」的真实原因，而不是 token 本身。
//   - 若 seed 换过很多次仍被 9074/9095 拦住，说明拦的是 SOLO 身份而非 ug 身份，
//     继续换 seed 没有意义（省掉无效操作）。
package panel

import (
	"fmt"
	"net/http"
	"sort"

	"traework2api/internal/auth"
)

// fpAccount 单号的指纹视图。
type fpAccount struct {
	UID        string `json:"uid"`
	Nickname   string `json:"nickname"`
	Realm      string `json:"realm"`
	MachineID  string `json:"machine_id"`
	DeviceID   string `json:"device_id"`
	DeviceSeed int64  `json:"device_seed"`
	// SoloDeviceID 是 SOLO 主链路**实际出站**的 X-Device-Id。
	// 直接等于 DeviceID（不参与 seed 派生），单独列一栏就是为了让这一点无法被误读。
	SoloDeviceID string `json:"solo_device_id"`
	// UgDeviceID 是 ug 族（签到/积分）实际出站的设备号，随 seed 变化。
	UgDeviceID string `json:"ug_device_id"`
	// Dup 该号的 machineId 或 deviceId 在全池里不是唯一。空 = 唯一。
	Dup []string `json:"dup,omitempty"`
	// Warn 只读体检告警：目前覆盖 solo 设备号段（UUID/4~9 开头实测持续 4011）。
	// 不参与选号，也不改任何发送逻辑。
	Warn []string `json:"warn,omitempty"`
}

// fingerprintReport 摊开全池的指纹分布。
//
// 只读：不修改任何凭证、不写盘、不发上游请求。
func (p *Panel) fingerprintReport(w http.ResponseWriter, r *http.Request) {
	list := p.cfg.Pool.List()
	rows := make([]fpAccount, 0, len(list))

	// machineId / deviceId 的重复统计：这是「同一台设备跑多个账号」的唯一可观测证据。
	mc := map[string]int{}
	dc := map[string]int{}
	for _, st := range list {
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		if a.MachineID != "" {
			mc[a.MachineID]++
		}
		if a.DeviceID != "" {
			dc[a.DeviceID]++
		}
	}

	for _, st := range list {
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		row := fpAccount{
			UID: st.UID, Nickname: a.Nickname, Realm: a.Realm(),
			MachineID: a.MachineID, DeviceID: a.DeviceID,
			DeviceSeed: a.DeviceSeedValue(),
			// SOLO 链路直接用 DeviceID（见包注释）：写死这一行，避免有人以为还有别的变换。
			SoloDeviceID: a.DeviceID,
			// ug 族的派生要 auth 包内部函数；面板层拿不到就如实留空，
			// 不在这里重算一遍（两处实现必然漂移）。
			UgDeviceID: "",
		}
		if a.MachineID != "" && mc[a.MachineID] > 1 {
			row.Dup = append(row.Dup, "machine_id")
		}
		if a.DeviceID != "" && dc[a.DeviceID] > 1 {
			row.Dup = append(row.Dup, "device_id")
		}
		if a.DeviceID != "" && !auth.SoloDeviceSegmentLooksOK(a.DeviceID) {
			row.Warn = append(row.Warn, "solo_device_id_segment")
		}
		rows = append(rows, row)
	}

	sort.Slice(rows, func(i, j int) bool { return rows[i].UID < rows[j].UID })

	bad := []fpAccount{}
	warned := []fpAccount{}
	for _, r := range rows {
		if len(r.Dup) > 0 {
			bad = append(bad, r)
		}
		if len(r.Warn) > 0 {
			warned = append(warned, r)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"total":    len(rows),
		"accounts": rows,
		// 摘要：有重复/号段异常就直接点出来，不用人自己扫表。
		"duplicates": bad,
		"warnings":   warned,
		"notes": []string{
			"solo_device_id 恒等于 device_id：SOLO 主链路的 X-Device-Id 是登录时固化的，轮换 device_seed 对它无效",
			"device_seed 只影响 ug 族（签到/积分）的派生身份",
			"若 duplicates 非空，说明多个账号共享同一台设备的标识——服务端会按「同设备多账号」处置，此时重登无效",
			"solo 设备号应为 16 位数字、1~3 开头；UUID 或 4~9 开头实测持续 4011（2026-12-13 池内 18 号全部吻合，dsh-trae-multi v0.13.4 同结论），需重登换号",
			fmt.Sprintf("unique machine_id=%d unique device_id=%d / %d 个账号", len(mc), len(dc), len(rows)),
		},
	})
}
