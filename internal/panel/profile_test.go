package panel

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/profile"
)

func newProfilePanel(t *testing.T) (*Panel, *profile.Store) {
	t.Helper()
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "u1", Nickname: "小明", AccessToken: "a"})
	pl.Add(&auth.Auth{UID: "u2", Nickname: "小红", AccessToken: "b"})
	store := profile.New(filepath.Join(t.TempDir(), "profiles.json"))
	return New(Config{Pool: pl, APIKey: "k", Profile: store}), store
}

func profileReq(t *testing.T, p *Panel, uid, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPatch, "/panel/api/accounts/"+uid+"/profile", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

func TestProfilePatchWritesAndClears(t *testing.T) {
	p, store := newProfilePanel(t)

	rec := profileReq(t, p, "u1", `{"remark":" 主力号 ","group":" 付费 "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch code=%d body=%s", rec.Code, rec.Body.String())
	}
	got := store.Get("u1")
	if got.Remark != "主力号" || got.Group != "付费" {
		t.Fatalf("trim 后应落库：%#v", got)
	}

	// 只改分组：备注必须保住（字段缺失 = 不改）。
	if rec := profileReq(t, p, "u1", `{"group":"免费"}`); rec.Code != http.StatusOK {
		t.Fatalf("patch2 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := store.Get("u1"); got.Remark != "主力号" || got.Group != "免费" {
		t.Fatalf("缺字段不该清空：%#v", got)
	}

	// 清空：空串 → 不落空条目，但也别把另一个字段带走。
	if rec := profileReq(t, p, "u1", `{"remark":""}`); rec.Code != http.StatusOK {
		t.Fatalf("clear code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := store.Get("u1"); got.Remark != "" || got.Group != "免费" {
		t.Fatalf("清备注应只清备注：%#v", got)
	}
}

func TestProfilePatchValidation(t *testing.T) {
	p, store := newProfilePanel(t)

	for _, tc := range []struct{ name, body string }{
		{"空对象", `{}`},
		{"未知字段", `{"remark":"x","admin":true}`},
		{"null", `{"remark":null}`},
		{"非字符串", `{"remark":123}`},
		{"非对象", `["x"]`},
		{"超长备注", `{"remark":"` + strings.Repeat("备", 65) + `"}`},
		{"超长分组", `{"group":"` + strings.Repeat("组", 33) + `"}`},
		{"换行", `{"remark":"a\nb"}`},
	} {
		if rec := profileReq(t, p, "u1", tc.body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	if got := store.Get("u1"); !got.Empty() {
		t.Fatalf("校验失败不应留下数据：%#v", got)
	}

	if rec := profileReq(t, p, "nope", `{"remark":"x"}`); rec.Code != http.StatusNotFound {
		t.Errorf("未知账号 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(store.Snapshot()) != 0 {
		t.Fatalf("未知账号不该写资料：%#v", store.Snapshot())
	}
}

func TestOverviewCarriesProfile(t *testing.T) {
	p, store := newProfilePanel(t)
	if _, err := store.Patch("u1", strPtr("主力号"), strPtr("付费")); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/panel/api/overview", nil)
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"remark":"主力号"`) || !strings.Contains(body, `"group":"付费"`) {
		t.Fatalf("overview 未带资料：%s", body)
	}
	// 没设过资料的账号不该吐空字段（前端靠 `a.group` 真假判断）。
	if strings.Contains(body, `"remark":""`) {
		t.Fatalf("空备注不该出现：%s", body)
	}
}

func TestRemoveAccountDropsProfile(t *testing.T) {
	p, store := newProfilePanel(t)
	if _, err := store.Patch("u1", strPtr("x"), nil); err != nil {
		t.Fatal(err)
	}
	if rec := profileReq(t, p, "u1", `{"remark":"y"}`); rec.Code != http.StatusOK {
		t.Fatalf("patch code=%d", rec.Code)
	}
	// 账号被移除后资料也清掉：UID 会被上游复用，留着等于把备注挂到别人的号上。
	dir := t.TempDir()
	p.cfg.AuthDir = dir
	authFile := filepath.Join(dir, "trae-u1.json")
	if err := os.WriteFile(authFile, []byte(`{"auth":{"accessToken":"a"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/u1/remove", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := store.Get("u1"); !got.Empty() {
		t.Fatalf("删除账号后资料应清空：%#v", got)
	}
}

func strPtr(s string) *string { return &s }
