package upstream

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

func TestParseInlineImage(t *testing.T) {
	png := base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	data, mime, ext, err := ParseInlineImage("data:image/png;base64,"+png, 0)
	if err != nil || string(data) != "png-bytes" || mime != "image/png" || ext != "png" {
		t.Fatalf("valid png: data=%q mime=%q ext=%q err=%v", data, mime, ext, err)
	}
	if _, _, _, err := ParseInlineImage("https://x/y.png", 0); err == nil {
		t.Error("远程 URL 应报错（只收内联 base64）")
	}
	if _, _, _, err := ParseInlineImage("data:image/bmp;base64,AAAA", 0); err == nil {
		t.Error("不支持的 MIME 应报错")
	}
	if _, _, _, err := ParseInlineImage("data:image/png;base64,!!!", 0); err == nil {
		t.Error("坏 base64 应报错")
	}
	if _, _, _, err := ParseInlineImage("data:image/png;base64,"+png, 3); err == nil {
		t.Error("超过 limit 应报错")
	}
}

func TestFlattenAgentV3WithImages(t *testing.T) {
	png := base64.StdEncoding.EncodeToString([]byte("new-png"))
	old := base64.StdEncoding.EncodeToString([]byte("old-png"))
	msgs := []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "旧图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + old}},
		}},
		map[string]any{"role": "assistant", "content": "好的"},
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "新图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + png}},
		}},
	}
	var uploaded []string
	upload := func(data []byte, mime string) (string, error) {
		uploaded = append(uploaded, string(data)+"|"+mime)
		return "img-1", nil
	}
	prompt, _, ids, err := flattenAgentV3(msgs, upload, 0, 0)
	if err != nil {
		t.Fatalf("flatten: %v", err)
	}
	if len(ids) != 1 || ids[0] != "img-1" {
		t.Fatalf("ids=%v", ids)
	}
	if len(uploaded) != 1 || uploaded[0] != "new-png|image/png" {
		t.Fatalf("只应上传当前轮图片：%v", uploaded)
	}
	if !strings.Contains(prompt, "旧图") || !strings.Contains(prompt, HistoricalImagePlaceholder) {
		t.Errorf("历史轮图片应换占位符：%q", prompt)
	}
	if !strings.Contains(prompt, "新图") || !strings.Contains(prompt, "[Image #1]") {
		t.Errorf("当前轮图片应带 [Image #1] 标记：%q", prompt)
	}
	// 没有 uploader：含图显式报错（一期行为不变）。
	if _, _, _, err := flattenAgentV3(msgs, nil, 0, 0); err == nil {
		t.Error("nil uploader 含图应报错")
	}
	// 上传失败：返回错误且不是 *AgentV3Error（调用方按 502 处理，不当 400）。
	_, _, _, err = flattenAgentV3(msgs, func([]byte, string) (string, error) {
		return "", fmt.Errorf("boom")
	}, 0, 0)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("上传失败应报错：%v", err)
	}
	var ae *AgentV3Error
	if errors.As(err, &ae) {
		t.Errorf("上传失败不该是 AgentV3Error（会被当 400）: %v", err)
	}
}

func TestUploadImageFlowAndCache(t *testing.T) {
	img := []byte("raw-image-bytes")
	png := base64.StdEncoding.EncodeToString(img)
	_ = png

	var calls []string
	var putAuth, putCRC, putCT string
	c := &Client{
		HTTP: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			calls = append(calls, r.Method+" "+r.URL.Path)
			ct := func(v string) http.Header { return http.Header{"Content-Type": []string{v}} }
			switch {
			case strings.HasSuffix(r.URL.Path, EpGetUploadURL):
				return &http.Response{StatusCode: 200, Header: ct("application/json"),
					Body: io.NopCloser(strings.NewReader(`{"Result":{"session_key":"sk","store_infos":[{"auth":"Bearer up","store_uri":"obj/x.png","override_resource_id":"res-9"}],"upload_hosts":["https://upload.example"]}}`))}, nil
			case r.Method == http.MethodPut:
				putAuth = r.Header.Get("Authorization")
				putCRC = r.Header.Get("Content-CRC32")
				putCT = r.Header.Get("Content-Type")
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			case strings.HasSuffix(r.URL.Path, EpCommitUpload):
				return &http.Response{StatusCode: 200, Header: ct("application/json"),
					Body: io.NopCloser(strings.NewReader(`{"Result":{"override_resource_id":"res-10"}}`))}, nil
			default:
				return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		})},
		AgentHost: "https://fake.example",
	}
	a := &auth.Auth{UID: "u1", AccessToken: "tok", DeviceID: "2510890148702852", MachineID: "c53d"}
	id, err := c.UploadImage(a, img, "image/png")
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if id != "res-10" {
		t.Fatalf("image_id=%q want res-10（commit 的 override 优先）", id)
	}
	if len(calls) != 3 {
		t.Fatalf("应打 3 个请求（get url → PUT → commit），实际 %v", calls)
	}
	if putAuth != "Bearer up" || putCT != "image/png" || putCRC != fmt.Sprintf("%08x", crc32.ChecksumIEEE(img)) {
		t.Errorf("PUT 头不对: auth=%q crc=%q ct=%q", putAuth, putCRC, putCT)
	}
	// 同一张图第二次：命中缓存，不再发请求。
	before := len(calls)
	id2, err := c.UploadImage(a, img, "image/png")
	if err != nil || id2 != id || len(calls) != before {
		t.Errorf("第二次应命中缓存: id=%q err=%v calls=%d→%d", id2, err, before, len(calls))
	}
}

func TestBuildAgentV3RequestBodyWithImage(t *testing.T) {
	acct := &auth.Auth{UID: "u1", AccessToken: "tok", DeviceID: "dev", MachineID: "mid"}
	png := base64.StdEncoding.EncodeToString([]byte("img"))
	payload := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + png}},
		}}},
	}
	req, err := BuildAgentV3Request(acct, payload, AgentV3Options{
		ModelKey: "m",
		UploadImage: func(d []byte, m string) (string, error) {
			if string(d) != "img" || m != "image/png" {
				t.Errorf("uploader got data=%q mime=%q", d, m)
			}
			return "img-42", nil
		},
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	ui, _ := body["user_input"].(map[string]any)
	msgs, _ := ui["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("user_input.messages 应有 text + image 两项，实际 %d：%v", len(msgs), msgs)
	}
	imgItem, _ := msgs[1].(map[string]any)
	if imgItem["type"] != "image" || imgItem["image_id"] != "img-42" {
		t.Errorf("image item = %v", imgItem)
	}
	if q, _ := body["query"].(string); !strings.Contains(q, "img-42") || !strings.Contains(q, "[Image #1]") {
		t.Errorf("query 应带 image_id 与 [Image #1]：%s", q)
	}
}
