package server

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/selfupdate"
)

// releaseCache 是保护 GitHub 配额的那一层：未认证的 API 只有 60 次/小时/IP，
// 而顶栏的"有新版本"提示每次整页加载都会查一次。缓存一旦失效，用户多开几个
// 标签页就会把配额耗光，之后真想更新反而查不动。

func newTestCache(fetch func(context.Context, *http.Client) (*selfupdate.Release, error)) *releaseCache {
	return &releaseCache{fetch: fetch}
}

func TestReleaseCacheServesFromCache(t *testing.T) {
	calls := 0
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls++
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	for range 5 {
		rel, err := c.get(t.Context(), nil, false)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if rel.TagName != "v0.3.8" {
			t.Fatalf("TagName = %q", rel.TagName)
		}
	}
	if calls != 1 {
		t.Errorf("5 次查询只应回源 1 次，实际 %d 次", calls)
	}
}

func TestReleaseCacheForceBypasses(t *testing.T) {
	calls := 0
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls++
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	if _, err := c.get(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}
	// 用户点「检查更新」必须拿到实时结果，否则刚发布的版本要等缓存过期才看得见。
	if _, err := c.get(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("force 应绕过缓存，期望回源 2 次，实际 %d 次", calls)
	}
}

func TestReleaseCacheExpiresAfterTTL(t *testing.T) {
	calls := 0
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls++
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	if _, err := c.get(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}
	// 把落库时间往前拨到刚过期，模拟 TTL 到点。
	c.at = time.Now().Add(-releaseTTL - time.Second)
	if _, err := c.get(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("TTL 过期后应重新回源，期望 2 次，实际 %d 次", calls)
	}
}

func TestReleaseCacheUsesShorterTTLForErrors(t *testing.T) {
	calls := 0
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls++
		return nil, errors.New("github 不可达")
	})

	if _, err := c.get(t.Context(), nil, false); err == nil {
		t.Fatal("期望返回错误")
	}
	// 失败结果也要缓存一会儿，否则 GitHub 不可达时每次页面加载都白等一次超时。
	if _, err := c.get(t.Context(), nil, false); err == nil {
		t.Fatal("期望返回错误")
	}
	if calls != 1 {
		t.Errorf("错误应短时缓存，期望回源 1 次，实际 %d 次", calls)
	}

	// 但错误的 TTL 必须明显短于成功的，网络恢复后要能很快自愈。
	if releaseErrTTL >= releaseTTL {
		t.Fatalf("错误 TTL(%v) 必须短于成功 TTL(%v)", releaseErrTTL, releaseTTL)
	}
	c.at = time.Now().Add(-releaseErrTTL - time.Second)
	if _, err := c.get(t.Context(), nil, false); err == nil {
		t.Fatal("期望返回错误")
	}
	if calls != 2 {
		t.Errorf("错误 TTL 过期后应重试，期望 2 次，实际 %d 次", calls)
	}
}

func TestReleaseCacheDoesNotPoisonOnCallerCancel(t *testing.T) {
	good := &selfupdate.Release{TagName: "v0.3.8"}
	c := newTestCache(func(ctx context.Context, _ *http.Client) (*selfupdate.Release, error) {
		return good, nil
	})
	if _, err := c.get(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}

	// 访客关掉标签页会取消请求。那不代表 GitHub 有问题，绝不能把"已取消"
	// 写进缓存——否则接下来 30 分钟内每个访客都会收到一条莫名其妙的错误。
	c.fetch = func(ctx context.Context, _ *http.Client) (*selfupdate.Release, error) {
		return nil, ctx.Err()
	}
	c.at = time.Now().Add(-releaseTTL - time.Second) // 让缓存过期，逼它回源

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.get(ctx, nil, false); err == nil {
		t.Fatal("调用方已取消时应把错误透传给它")
	}

	// 关键不变量：被取消的那一次不留下任何痕迹——缓存里既没有"已取消"这个错误，
	// 也还保着上一次的好结果。
	if c.err != nil {
		t.Fatalf("取消错误不应写进缓存，得到 %v", c.err)
	}
	if c.rel == nil || c.rel.TagName != "v0.3.8" {
		t.Fatalf("缓存应保留上一次的好结果，得到 %+v", c.rel)
	}

	// 那次取消没换来任何新数据，所以下一个访客理应重新回源——而且能正常拿到结果，
	// 不会被上一次的取消连累。
	c.fetch = func(context.Context, *http.Client) (*selfupdate.Release, error) {
		return good, nil
	}
	rel, err := c.get(t.Context(), nil, false)
	if err != nil {
		t.Fatalf("取消之后的正常请求不应报错: %v", err)
	}
	if rel == nil || rel.TagName != "v0.3.8" {
		t.Fatalf("应拿到正常结果，得到 %+v", rel)
	}
}

// 回归：回源时锁不能一直握着。旧实现把整个 GitHub 请求放在锁内，全局单例的
// releaseCache 被 /api/update/check 和 /api/update/apply 共用，一次慢查询就会让
// apply 先排队等满 20s 超时、然后自己再回源一次。
func TestReleaseCacheDoesNotHoldLockDuringFetch(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		close(entered)
		<-release
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = c.get(t.Context(), nil, false)
	}()
	<-entered // fetch 已经开始

	// 旧实现这里必然阻塞（写锁被 fetch 持有）。用 TryLock 直接断言"锁是空的"。
	if !c.mu.TryLock() {
		t.Fatal("回源期间不应持有锁：并发的 check/apply 会被一次慢查询拖住")
	}
	c.mu.Unlock()

	close(release)
	<-done
}

// 回归：两次并发回源只能打一次 GitHub。
// 注意不能在"等到 fetch 被调用之后再放行第一个请求"这种写法里判定——in-flight 窗口
// 本身很短，那样断言的是调度运气而不是实现。这里干脆让两次调用同时起步。
func TestReleaseCacheCoalescesConcurrentFetches(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls.Add(1)
		<-release // 第二个请求必然在此期间到达
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]*selfupdate.Release, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			rel, err := c.get(t.Context(), nil, false)
			if err != nil {
				t.Errorf("get: %v", err)
			}
			results[i] = rel
		}(i)
	}
	close(start)
	// 两个请求都停在 in-flight 上之后才放行 fetch。
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if n := calls.Load(); n != 1 {
		t.Errorf("并发查询应合并成 1 次回源，实际 %d 次", n)
	}
	for i, rel := range results {
		if rel == nil || rel.TagName != "v0.3.8" {
			t.Errorf("第 %d 个等待者应拿到同一个结果，得到 %+v", i, rel)
		}
	}
}

// 回归：等待者必须能被自己的 ctx 打断，而不是无限期挂在别人的请求上。
func TestReleaseCacheWaiterHonorsOwnContext(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		close(entered)
		<-release
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	go func() { _, _ = c.get(context.Background(), nil, false) }()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.get(ctx, nil, false)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("调用方已取消时应返回错误")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("等待者没有响应自己的 ctx：会一直挂在别人的请求上")
	}
}

// 更新与回滚共用 updateHub.running。回滚原来只 snapshot() 读一次、从不置位，
// 于是两个并发回滚会同时去 rename artex/artex.old，可能把两边都搬没了。
func TestUpdateHubMutualExclusion(t *testing.T) {
	var h updateHub
	h.subs = map[chan updateProgress]struct{}{}

	if !h.begin() {
		t.Fatal("第一次 begin 应成功")
	}
	if h.begin() {
		t.Fatal("已有更新/回滚在途时 begin 必须失败（这就是回滚缺的 CAS 置位）")
	}
	if _, running := h.snapshot(); !running {
		t.Fatal("置位后 snapshot 应报告 running")
	}

	h.finish(selfupdate.PhaseFailed, -1, "回滚失败")
	if _, running := h.snapshot(); running {
		t.Fatal("finish 必须释放 running，否则后续更新/回滚会被永久挡在 409")
	}
	if !h.begin() {
		t.Fatal("释放后应能重新开始")
	}
	h.finish(selfupdate.PhaseIdle, -1, "")
}
