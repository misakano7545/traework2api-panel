package deviceproof

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// icubeKeyPrefix storage.json 里设备凭证键的前缀，后面直接拼 deviceId。
const icubeKeyPrefix = "iCubeAuthInfo://icube-dc:"

// storageKeyMachineID telemetry.machineId —— 客户端上报的设备指纹之一，
// 与 deviceId 一起构成「这台设备」的身份。换设备号而不换它，20403 会拒。
const storageKeyMachineID = "telemetry.machineId"

// StoragePaths 列出候选的 Trae 客户端 storage.json 路径（按平台）。
//
// 只读用户自己机器上的客户端数据目录：这是用户自己的登录凭证，
// 不做任何外传，也不需要管理员权限。
func StoragePaths() []string {
	var out []string
	if appdata := os.Getenv("APPDATA"); appdata != "" {
		// Windows：国内版叫 "Trae CN"；国际版是 "Trae"（社区反馈两种都出现过）
		for _, app := range []string{"Trae CN", "TRAE SOLO CN", "Trae", "Trae SOLO CN"} {
			out = append(out, filepath.Join(appdata, app, "User", "globalStorage", "storage.json"))
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		// macOS / Linux 的等价路径
		out = append(out,
			filepath.Join(home, "Library", "Application Support", "Trae CN", "User", "globalStorage", "storage.json"),
			filepath.Join(home, ".config", "Trae CN", "User", "globalStorage", "storage.json"),
		)
	}
	return out
}

// ExtractCredentials 扫描本机 Trae 客户端，返回全部可解出的设备凭证。
//
// 找不到文件 / 解密失败一律跳过（返回空表），不返回错误：
// DeviceProof 是**增强**而不是依赖，缺了要能回落成「无 proof 的老路径」，
// 不能因为本机没装客户端就让整个换票流程失败。
func ExtractCredentials() []Credential {
	seen := map[string]bool{}
	var out []Credential
	for _, path := range StoragePaths() {
		creds := extractFrom(path)
		for _, c := range creds {
			if seen[c.DeviceID] {
				continue
			}
			seen[c.DeviceID] = true
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	return out
}

func extractFrom(path string) []Credential {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	machineID := ""
	if v, ok := obj[storageKeyMachineID]; ok {
		_ = json.Unmarshal(v, &machineID)
	}
	var out []Credential
	for k, v := range obj {
		deviceID, ok := strings.CutPrefix(k, icubeKeyPrefix)
		if !ok || deviceID == "" {
			continue
		}
		var b64 string
		if json.Unmarshal(v, &b64) != nil {
			continue
		}
		plain, err := TCDecrypt(b64, false)
		if err != nil {
			continue
		}
		var inner struct {
			PrivateKeyPEM string `json:"privateKeyPEM"`
		}
		if json.Unmarshal(plain, &inner) != nil || !strings.Contains(inner.PrivateKeyPEM, "BEGIN") {
			continue
		}
		out = append(out, Credential{
			DeviceID:   deviceID,
			MachineID:  machineID,
			PrivateKey: inner.PrivateKeyPEM,
			SourceApp:  "trae-client",
		})
	}
	return out
}

// ErrNoCredential 表示本机没有可用的设备凭证（用户没装 Trae 客户端）。
var ErrNoCredential = errors.New("本机未找到 Trae 客户端设备凭证")
