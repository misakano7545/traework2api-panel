// solodevice.go SOLO 设备号的合法域（2026-12-13 实测）。
//
// 上游把 X-Device-Id 按十进制数值解析后做范围校验：超过 4503599627370494
// （2^52-2）整条请求回 4011；32 位十六进制必然越界。长度本身不是判据
// （12~15 位纯数字都能过，前导 0 按数值解析），所以这里不额外校验长度。
//
// 参考实测：XDTrees/dsh-xdpool#275 的边界二分（...494 通过、...495 立刻 4011），
// 以及本机 19 个账号的分层（<=2^52-2 的 4 个全活，越界 6 个、32hex 9 个全 4011）。
package auth

import (
	"crypto/rand"
	"fmt"
	"math/big"
)

// maxSoloDeviceID = 2^52 - 2，上游 X-Device-Id 的合法上界。
var maxSoloDeviceID = big.NewInt(4503599627370494)

// LegalSoloDeviceID 判断设备号能否被 SOLO 接受：纯十进制且数值 <= 2^52-2。
func LegalSoloDeviceID(dev string) bool {
	if dev == "" {
		return false
	}
	for i := 0; i < len(dev); i++ {
		if dev[i] < '0' || dev[i] > '9' {
			return false
		}
	}
	v, ok := new(big.Int).SetString(dev, 10)
	return ok && v.Cmp(maxSoloDeviceID) <= 0
}

// NewSoloDeviceID 生成一个恒合法的设备号：16 位十进制，首位 1~3
// （最大 3.99e15 < 2^52-2），其余 15 位随机。
func NewSoloDeviceID() (string, error) {
	first, err := rand.Int(rand.Reader, big.NewInt(3))
	if err != nil {
		return "", err
	}
	rest, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d%015d", first.Int64()+1, rest.Int64()), nil
}

// SoloDeviceIDOrDefault 原值合法就原样沿用（复用官方客户端身份），
// 否则生成一个新的合法值。导入凭证、迁移旧数据都走这里。
func SoloDeviceIDOrDefault(orig string) (string, error) {
	if LegalSoloDeviceID(orig) {
		return orig, nil
	}
	return NewSoloDeviceID()
}
