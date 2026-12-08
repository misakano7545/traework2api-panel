package pool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSidecarPathDerivesFromStateFile(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"state.json", "state.sidecar.json"},
		{filepath.Join("data", "state.json"), filepath.Join("data", "state.sidecar.json")},
		{filepath.Join("data", "pool-state.json"), filepath.Join("data", "pool-state.sidecar.json")},
		{filepath.Join("data", "state"), filepath.Join("data", "state.sidecar.json")},
	}
	for _, c := range cases {
		if got := SidecarPath(c.in); got != c.want {
			t.Errorf("SidecarPath(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

func TestStateSidecarRoundTrip(t *testing.T) {
	fp := SidecarPath(filepath.Join(t.TempDir(), "state.json"))
	until := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	accounts := map[string]stateSidecarAccount{
		"u1": {
			FailLadders:     map[string]*failLadder{ladderBreaker: {Count: 1, Streak: 2, LastFail: until}},
			ClaimUntil:      until,
			ClaimReason:     "9074",
			PendingUntil:    until.Add(time.Hour),
			PendingReason:   "复核未翻转",
			RotateDay:       "2026-12-07",
			RotateCount:     1,
			LastRotate:      until,
			RotateHaltUntil: until.Add(2 * time.Hour),
		},
	}
	if err := writeStateSidecar(fp, accounts); err != nil {
		t.Fatal(err)
	}
	res := readStateSidecar(fp)
	if res.Status != sidecarOK || !res.Writable || !res.Present {
		t.Fatalf("读取结果不对: %+v", res)
	}
	if res.Version != StateSidecarVersion {
		t.Fatalf("version=%d want %d", res.Version, StateSidecarVersion)
	}
	got := res.Accounts["u1"]
	if got.ClaimReason != "9074" || got.RotateCount != 1 || got.FailLadders[ladderBreaker].Streak != 2 {
		t.Fatalf("字段丢失: %+v", got)
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"version": 1`) {
		t.Fatalf("落盘必须带版本号:\n%s", raw)
	}
}

func TestStateSidecarUnknownVersionIsPreserved(t *testing.T) {
	fp := SidecarPath(filepath.Join(t.TempDir(), "state.json"))
	raw := []byte(`{"version":99,"accounts":{"u1":{"checkin_claim_reason":"future"}}}`)
	if err := os.WriteFile(fp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	res := readStateSidecar(fp)
	if res.Status != sidecarWrongVersion {
		t.Fatalf("status=%v want wrongVersion", res.Status)
	}
	if res.Writable || !res.Present {
		t.Fatalf("未来版本必须保留且不可写: %+v", res)
	}
	if res.Accounts["u1"].ClaimReason != "" {
		t.Fatal("不认识的版本不得合并进主状态")
	}
	after, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(raw) {
		t.Fatalf("未来版本文件被改动:\nbefore=%s\nafter=%s", raw, after)
	}
}

func TestStateSidecarTruncatedArchived(t *testing.T) {
	fp := SidecarPath(filepath.Join(t.TempDir(), "state.json"))
	if err := os.WriteFile(fp, []byte(`{"version":1,"accounts":{"u1":`), 0o600); err != nil {
		t.Fatal(err)
	}
	res := readStateSidecar(fp)
	if res.Status != sidecarUnreadable || !res.Writable {
		t.Fatalf("坏文件应可重新开始: %+v", res)
	}
	if res.Archived == "" {
		t.Fatal("坏文件必须留证")
	}
	if _, err := os.Stat(fp); !os.IsNotExist(err) {
		t.Fatalf("坏文件应被改名挪走: %v", err)
	}
	if _, err := os.Stat(res.Archived); err != nil {
		t.Fatalf("留证副本不存在: %v", err)
	}
}

func TestStateSidecarFallsBackToBak(t *testing.T) {
	fp := SidecarPath(filepath.Join(t.TempDir(), "state.json"))
	first := map[string]stateSidecarAccount{"u1": {ClaimReason: "first"}}
	if err := writeStateSidecar(fp, first); err != nil {
		t.Fatal(err)
	}
	second := map[string]stateSidecarAccount{"u1": {ClaimReason: "second"}}
	if err := writeStateSidecar(fp, second); err != nil { // 上一代写入 .bak
		t.Fatal(err)
	}
	if err := os.WriteFile(fp, make([]byte, 128), 0o600); err != nil { // 断电全零
		t.Fatal(err)
	}
	res := readStateSidecar(fp)
	if res.Status != sidecarOK {
		t.Fatalf("应回退到 .bak，实得 %+v", res)
	}
	if res.Accounts["u1"].ClaimReason != "first" {
		t.Fatalf(".bak 只往回一代，应读到 first，实得 %q", res.Accounts["u1"].ClaimReason)
	}
	if !res.Writable || !res.Present {
		t.Fatalf("回退后应可继续写: %+v", res)
	}
}
