package deviceproof

import (
	"os"
	"testing"
)

func TestExtractLocal(t *testing.T) {
	paths := StoragePaths()
	t.Logf("候选路径 %d 个", len(paths))
	exists := 0
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			exists++
			t.Logf("  存在: %s", p)
		}
	}
	creds := ExtractCredentials()
	t.Logf("解出凭证 %d 个（存在文件 %d 个）", len(creds), exists)
	for _, c := range creds {
		t.Logf("  deviceId=%s machineId=%s pem=%d字节", c.DeviceID, c.MachineID, len(c.PrivateKey))
	}
}
