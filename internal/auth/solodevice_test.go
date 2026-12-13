package auth

import "testing"

func TestLegalSoloDeviceID(t *testing.T) {
	cases := map[string]bool{
		"1096699235599451":   true,
		"1507699608565942":   true,
		"3854981915651417":   true,
		"4503599627370494":   true,  // 边界：2^52-2
		"4503599627370495":   false, // 边界 +1
		"0000437316014925":   true,  // 前导 0 按数值解析
		"123456789012":       true,  // 长度不是判据
		"e8b8ef2b4be7666119": false, // 十六进制
		"9723388509655933":   false, // 16 位但越界
		"":                   false,
		"12345678901234567":  false, // 越界
	}
	for in, want := range cases {
		if got := LegalSoloDeviceID(in); got != want {
			t.Errorf("LegalSoloDeviceID(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestNewSoloDeviceIDAlwaysLegal(t *testing.T) {
	for i := 0; i < 2000; i++ {
		dev, err := NewSoloDeviceID()
		if err != nil {
			t.Fatalf("NewSoloDeviceID: %v", err)
		}
		if len(dev) != 16 {
			t.Fatalf("len(%q) = %d, want 16", dev, len(dev))
		}
		if dev[0] < '1' || dev[0] > '3' {
			t.Fatalf("%q 首位不在 1~3", dev)
		}
		if !LegalSoloDeviceID(dev) {
			t.Fatalf("%q 生成了非法值", dev)
		}
	}
}

func TestSoloDeviceIDOrDefault(t *testing.T) {
	if got, err := SoloDeviceIDOrDefault("1096699235599451"); err != nil || got != "1096699235599451" {
		t.Fatalf("合法原值应原样保留，got %q err %v", got, err)
	}
	for _, bad := range []string{"", "e8b8ef2b4be76661197e125507038f09", "9723388509655933"} {
		got, err := SoloDeviceIDOrDefault(bad)
		if err != nil {
			t.Fatalf("OrDefault(%q): %v", bad, err)
		}
		if got == bad || !LegalSoloDeviceID(got) {
			t.Fatalf("OrDefault(%q) = %q，应为新的合法值", bad, got)
		}
	}
}
