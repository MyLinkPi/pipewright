package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestWebhookInvocationRecordsAndAPIMasking 覆盖逐次调用记录与项目 API:
// accepted / duplicate / 401 均留独立记录;原始 Body 与敏感头脱敏;跨项目与不存在资源返回 404。
func TestWebhookInvocationRecordsAndAPIMasking(t *testing.T) {
	srv, client, csrf, projectID, token, secret := setupWebhookServer(t)

	post := func(delivery, body string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/webhooks/"+token, strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("X-Gitee-Event", "Push Hook")
		req.Header.Set("X-Gitee-Token", secret)
		req.Header.Set("X-Gitee-Delivery", delivery)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("post webhook: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	body := `{"ref":"refs/heads/main","after":"abc123","note":"` + secret + `"}`
	post("invocation-accepted-1", body)
	post("invocation-accepted-1", body) // duplicate
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/webhooks/"+token, strings.NewReader(body))
	req.Header.Set("X-Gitee-Event", "Push Hook")
	req.Header.Set("X-Gitee-Token", "whsec_wrong")
	req.Header.Set("X-Gitee-Delivery", "invocation-invalid-1")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("invalid post: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid signature status = %d", resp.StatusCode)
	}

	listResp := doJSON(t, client, http.MethodGet,
		srv.URL+"/api/projects/"+projectID+"/hooks?type=webhook.receive&limit=100", csrf, "")
	raw, _ := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d: %s", listResp.StatusCode, raw)
	}
	var list struct {
		Items []struct {
			ID      string  `json:"id"`
			Status  string  `json:"status"`
			RunID   *string `json:"runId"`
			Outcome *string `json:"outcome"`
			Webhook *struct {
				Branch *string `json:"branch"`
				Commit *string `json:"commit"`
			} `json:"webhook"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("want 3 independent invocation records, got %d: %s", len(list.Items), raw)
	}
	statuses := map[string]int{}
	var acceptedID string
	for _, item := range list.Items {
		statuses[item.Status]++
		if item.Status == "success" && acceptedID == "" {
			acceptedID = item.ID
			if item.RunID == nil {
				t.Fatal("accepted invocation should link to created run")
			}
		}
	}
	if statuses["success"] != 1 || statuses["skipped"] != 1 || statuses["failed"] != 1 {
		t.Fatalf("unexpected statuses: %#v", statuses)
	}
	if acceptedID == "" {
		t.Fatal("accepted invocation not found")
	}

	// 列表只下发摘要:每条记录都不得带完整 response 大字段。按键名判断而非对整段 JSON
	// 做子串匹配,免得 context / error 文本里出现同名字面量时误报。
	var listKeys struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &listKeys); err != nil {
		t.Fatalf("decode list keys: %v", err)
	}
	for _, keys := range listKeys.Items {
		if _, has := keys["response"]; has {
			t.Fatalf("list must not ship full response payload: %s", raw)
		}
	}

	// 「结果」列:列表直接下发处理结果码与触发分支,无需逐条打开详情。
	wantOutcome := map[string]string{"success": "accepted", "skipped": "duplicate", "failed": "unauthorized"}
	for _, item := range list.Items {
		if item.Outcome == nil || *item.Outcome != wantOutcome[item.Status] {
			t.Fatalf("%s record outcome = %v, want %q: %s", item.Status, item.Outcome, wantOutcome[item.Status], raw)
		}
		if item.Status == "failed" {
			if item.Webhook != nil {
				t.Fatalf("rejected request has no branch to show: %#v", item.Webhook)
			}
			continue
		}
		if item.Webhook == nil || item.Webhook.Branch == nil || *item.Webhook.Branch != "main" || item.Webhook.Commit == nil || *item.Webhook.Commit != "abc123" {
			t.Fatalf("%s record should carry branch main @ abc123: %#v", item.Status, item.Webhook)
		}
	}

	detailResp := doJSON(t, client, http.MethodGet,
		srv.URL+"/api/projects/"+projectID+"/hooks/"+acceptedID, csrf, "")
	raw, _ = io.ReadAll(detailResp.Body)
	_ = detailResp.Body.Close()
	if detailResp.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d: %s", detailResp.StatusCode, raw)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("detail leaked webhook secret or raw body secret: %s", raw)
	}
	if !strings.Contains(string(raw), "[MASKED]") {
		t.Fatalf("detail should contain masked header/body marker: %s", raw)
	}
	var detail struct {
		Item struct {
			Request map[string]any `json:"request"`
		} `json:"item"`
		Children []json.RawMessage `json:"children"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	headers, ok := detail.Item.Request["headers"].(map[string]any)
	if !ok {
		t.Fatalf("headers missing: %#v", detail.Item.Request)
	}
	if maskedHeader(headers, "X-Gitee-Token") == false {
		t.Fatalf("token header not masked: %#v", headers)
	}
	if detail.Item.Request["tokenHeaderPresent"] != true || detail.Item.Request["bodySignaturePresent"] != false {
		t.Fatalf("presence flags should remain booleans: %#v", detail.Item.Request)
	}

	// 不存在的调用 id 与不存在项目都不能借项目 URL 读取到数据。
	randomResp := doJSON(t, client, http.MethodGet,
		srv.URL+"/api/projects/"+projectID+"/hooks/not-a-real-id", csrf, "")
	_ = randomResp.Body.Close()
	if randomResp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing invocation status = %d, want 404", randomResp.StatusCode)
	}
	missingProjectResp := doJSON(t, client, http.MethodGet,
		srv.URL+"/api/projects/not-a-real-project/hooks", csrf, "")
	_ = missingProjectResp.Body.Close()
	if missingProjectResp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing project status = %d, want 404", missingProjectResp.StatusCode)
	}
}

func maskedHeader(headers map[string]any, name string) bool {
	values, ok := headers[name].([]any)
	return ok && len(values) == 1 && values[0] == "[MASKED]"
}
