package objectstore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestAliyunClientHonorsDeadline 覆盖阿里云客户端对 ctx 截止时间的响应:官方 SDK 的
// GetBucketInfo / ListBuckets / CreateBucket 不透传 ctx,由 awaitCtx 在 ctx 结束时先行返回;
// ListObjects 经 WithContext 取消请求。网关接受连接但永不应答(最坏故障形态):每个调用都必须
// 在 ctx 截止后立刻返回,而不是等 SDK 自身的 HTTP 超时(连接 30s / 响应头 60s)。
func TestAliyunClientHonorsDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 永不应答:挂到客户端断开或测试结束。
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release) // 先放行 handler,避免 srv.Close 等待未决请求

	c, err := newAliyunOSSClient(strings.TrimPrefix(srv.URL, "http://"), false, "ak", "sk", "bkt")
	if err != nil {
		t.Fatalf("newAliyunOSSClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	const guard = 5 * time.Second
	cases := []struct {
		name       string
		call       func() error
		wantCtxErr bool // 经 awaitCtx 返回的错误即 ctx.Err()
	}{
		{name: "VerifyBucket", wantCtxErr: true, call: func() error { return c.VerifyBucket(ctx) }},
		{name: "CreateBucket", wantCtxErr: true, call: func() error {
			// CreateBucket 是可选能力(bucketCreator),不在 ObjectClient 接口上。
			return c.(bucketCreator).CreateBucket(ctx, "newbkt")
		}},
		{name: "ListBuckets", wantCtxErr: true, call: func() error {
			_, err := c.ListBuckets(ctx)
			return err
		}},
		// ListObjects 由 SDK 自行包装网络错误,只断言「有界失败」。
		{name: "ListPage", call: func() error {
			_, err := c.ListPage(ctx, ListPageInput{MaxKeys: 10})
			return err
		}},
	}
	for _, tc := range cases {
		done := make(chan error, 1)
		go func() { done <- tc.call() }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("%s: 网关不应答应失败", tc.name)
			}
			if tc.wantCtxErr && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s: 应返回 ctx 截止错误, got %v", tc.name, err)
			}
		case <-time.After(guard):
			t.Fatalf("%s: 未在 ctx 截止后返回(挂住超过 %v)", tc.name, guard)
		}
	}
}
