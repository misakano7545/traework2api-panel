package panel

import (
	"regexp"
	"testing"
)

func TestLoginIdentityMatchesOfficialIDShape(t *testing.T) {
	for i := 0; i < 32; i++ {
		machine, device, privateKey, source, err := loginIdentity("cn")
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(machine) {
			t.Fatalf("machineId=%q，应为 64 位小写十六进制", machine)
		}
		if !regexp.MustCompile(`^[1-9][0-9]{15}$`).MatchString(device) {
			t.Fatalf("deviceId=%q，应为首位非零的 16 位数字", device)
		}
		if privateKey != "" || source != "" {
			t.Fatalf("纯随机身份不应读取本机 Trae 凭证: private=%v source=%q",
				privateKey != "", source)
		}
	}
}
