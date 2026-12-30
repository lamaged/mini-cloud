package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mini-cloud/internal/driver"
	"mini-cloud/internal/model"
)

// fakeURLDriver Link 返回带签名参数的 CDN URL（模拟天翼/移动 302 型驱动）
type fakeURLDriver struct {
	fakeRaw
	baseURL   string // 测试服务器地址（httptest）
	linkCalls atomic.Int32
	expiry    string // URL 中的 Expires 值（unix 秒；空则无过期参数）
}

func (f *fakeURLDriver) Link(ctx context.Context, p string) (*model.Link, error) {
	f.linkCalls.Add(1)
	p = path.Clean("/" + p)[1:]
	if _, ok := f.files[p]; !ok {
		return nil, os.ErrNotExist
	}
	u := f.baseURL + "/" + p + "?Signature=abc"
	if f.expiry != "" {
		u += "&Expires=" + f.expiry
	}
	return &model.Link{URL: u, Header: http.Header{"User-Agent": {"Mozilla/5.0"}}}, nil
}

// TestParseURLExpiry 签名过期解析（天翼 Expires / 移动 X-Amz-Date+Expires）
func TestParseURLExpiry(t *testing.T) {
	// 天翼：unix 秒
	u, _ := url.Parse("http://x/?Signature=s&Expires=1795091763")
	exp, ok := parseURLExpiry(u)
	if !ok || exp.Unix() != 1795091763 {
		t.Errorf("天翼 Expires 解析: %v %v", exp, ok)
	}
	// 13 位毫秒
	u2, _ := url.Parse("http://x/?Expires=1795091763000")
	exp2, _ := parseURLExpiry(u2)
	if exp2.Unix() != 1795091763 {
		t.Errorf("毫秒 Expires: %v", exp2)
	}
	// 移动：X-Amz-Date + X-Amz-Expires
	u3, _ := url.Parse("http://x/?X-Amz-Date=20261114T151008Z&X-Amz-Expires=900&X-Amz-Signature=s")
	exp3, ok3 := parseURLExpiry(u3)
	want := time.Date(2026, 11, 14, 15, 25, 8, 0, time.UTC)
	if !ok3 || !exp3.Equal(want) {
		t.Errorf("移动过期解析: %v %v want %v", exp3, ok3, want)
	}
	// 无法解析
	u4, _ := url.Parse("http://x/?Signature=s")
	if _, ok4 := parseURLExpiry(u4); ok4 {
		t.Error("无过期参数应返回 ok=false")
	}
}

// rangeCDN 模拟支持 Range 的 CDN
type rangeCDN struct {
	data            []byte
	byPath          map[string][]byte // 按路径提供内容（manifest 与对象同服）
	requests        atomic.Int32
	serve200        bool // 模拟忽略 Range
	fail403         atomic.Bool
	recoverAfter1   atomic.Bool  // 仅第一次 403，之后恢复正常（换签名恢复测试）
	failNext        atomic.Bool  // 下一次请求失败一次后恢复（缓冲中途 403 测试）
	mismatchNext    atomic.Bool  // 下一次请求 Content-Range 错位一次后恢复
	truncateNext    atomic.Bool  // 下一次 206 响应短 body（Content-Range 声称未到文件尾）一次
	truncateAlways  atomic.Bool  // 每次 206 响应都短 body（持久传输截断）
	extraByteAlways atomic.Bool  // 每次 206 在 Content-Range 声明之外多发 1 字节
	expandEnd       atomic.Int64 // >0：206 的 Content-Range 结束位置向后扩该字节数（body 同步扩）
	unknownTotal    atomic.Bool  // Content-Range 返回 bytes a-b/*（总额未知，P7）
	shortWindow     atomic.Bool  // 每次 206 只返回 ≤128 KiB 的合法短窗口（P9）
	etagVal         atomic.Value // string：206 响应 ETag（未设置/空 = 不发）
	etagAfterFirst  atomic.Value // string：第 1 个请求之后改用该 ETag
	totalAfterFirst atomic.Value // int64：第 1 个请求之后 Content-Range 总长改用该值
	lastUA          atomic.Value // 最近一次请求的 User-Agent
}

func (c *rangeCDN) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqNo := c.requests.Add(1)
	c.lastUA.Store(r.Header.Get("User-Agent"))
	if c.byPath != nil {
		if d, ok := c.byPath[r.URL.Path]; ok {
			c.data = d
		}
	}
	if c.failNext.CompareAndSwap(true, false) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if c.fail403.Load() && !(c.recoverAfter1.Load() && reqNo > 1) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	rangeHdr := r.Header.Get("Range")
	if c.serve200 || rangeHdr == "" {
		w.Write(c.data)
		return
	}
	var start, end int64
	if _, err := fmt.Sscanf(rangeHdr, "bytes=%d-%d", &start, &end); err != nil {
		http.Error(w, "bad range", http.StatusBadRequest)
		return
	}
	if start >= int64(len(c.data)) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(c.data)))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if end >= int64(len(c.data)) {
		end = int64(len(c.data)) - 1
	}
	// P9 合法短窗口：先截短，再写头（头必须与实际发送一致）
	if c.shortWindow.Load() && end-start+1 > 128<<10 {
		end = start + (128 << 10) - 1
	}
	if inc := c.expandEnd.Load(); inc > 0 {
		end += inc
		if end >= int64(len(c.data)) {
			end = int64(len(c.data)) - 1
		}
	}
	total := int64(len(c.data))
	if reqNo > 1 {
		if v := c.totalAfterFirst.Load(); v != nil {
			total = v.(int64)
		}
	}
	if c.mismatchNext.CompareAndSwap(true, false) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start+1, end, total))
	} else if c.unknownTotal.Load() {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/*", start, end))
	} else {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	}
	etag := ""
	if v := c.etagVal.Load(); v != nil {
		etag = v.(string)
	}
	if reqNo > 1 {
		if v := c.etagAfterFirst.Load(); v != nil {
			etag = v.(string)
		}
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.WriteHeader(http.StatusPartialContent)
	if c.truncateNext.CompareAndSwap(true, false) || c.truncateAlways.Load() {
		// 传输截断：只写一半，但 Content-Range 声称完整
		w.Write(c.data[start : start+(end-start)/2])
		return
	}
	w.Write(c.data[start : end+1])
	if c.extraByteAlways.Load() {
		w.Write([]byte{0xEE}) // 声明区间之外多发 1 字节（审核 P1 边界）
	}
}

// newTestUpstream 构造连到 httptest CDN 的上游（驱动 Link 返回该服务器 URL）
func newTestUpstream(t *testing.T, data []byte, expiry string) (*Upstream, *rangeCDN, *fakeURLDriver) {
	t.Helper()
	cdn := &rangeCDN{data: data}
	ts := httptest.NewServer(cdn)
	t.Cleanup(ts.Close)
	drv := &fakeURLDriver{baseURL: ts.URL, expiry: expiry}
	drv.files = map[string][]byte{"backup/_mc/o/xx.bin": data}
	u, err := NewUpstream(context.Background(), drv, "backup/_mc/o/xx.bin", &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewUpstream: %v", err)
	}
	return u, cdn, drv
}

// TestUpstreamRandomRead 随机读：单块请求、内容正确、UA 透传
func TestUpstreamRandomRead(t *testing.T) {
	data := make([]byte, 3<<20) // 3 MiB
	for i := range data {
		data[i] = byte(i % 251)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	p := make([]byte, 1000)
	n, err := u.ReadAt(p, 123456)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if n != 1000 {
		t.Fatalf("n = %d", n)
	}
	for i := range p {
		if p[i] != byte((int64(123456)+int64(i))%251) {
			t.Fatalf("内容不符 at %d", i)
		}
	}
	if cdn.requests.Load() != 1 {
		t.Errorf("随机读应只发 1 次请求，实际 %d", cdn.requests.Load())
	}
	if ua, _ := cdn.lastUA.Load().(string); ua != "Mozilla/5.0" {
		t.Errorf("UA 未透传: %q", ua)
	}
}

// TestUpstreamSequentialBuffering 顺序读：后续偏移走缓冲、不新增请求（P9 契约②）
func TestUpstreamSequentialBuffering(t *testing.T) {
	data := make([]byte, 4<<20)
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	p := make([]byte, 1000)
	if _, err := u.ReadAt(p, 0); err != nil {
		t.Fatalf("ReadAt 0: %v", err)
	}
	if _, err := u.ReadAt(p, 1000); err != nil {
		t.Fatalf("ReadAt 1000: %v", err)
	}
	if _, err := u.ReadAt(p, 2000); err != nil {
		t.Fatalf("ReadAt 2000: %v", err)
	}
	// 三次顺序读只应发 1 次（大段缓冲）
	if cdn.requests.Load() != 1 {
		t.Errorf("顺序读应只发 1 次请求，实际 %d", cdn.requests.Load())
	}
}

// TestUpstreamBackwardSeekInvalidates 反向 Seek：缓冲失效、重新请求（P9 契约③）
func TestUpstreamBackwardSeekInvalidates(t *testing.T) {
	data := make([]byte, 4<<20)
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	p := make([]byte, 1000)
	if _, err := u.ReadAt(p, 2<<20); err != nil {
		t.Fatalf("ReadAt 2M: %v", err)
	}
	reqs := cdn.requests.Load()
	if _, err := u.ReadAt(p, 100); err != nil { // 反向：远小于缓冲起点
		t.Fatalf("ReadAt 100: %v", err)
	}
	if cdn.requests.Load() == reqs {
		t.Error("反向 Seek 应重新请求（缓冲已失效）")
	}
}

// TestUpstream403Refresh 403 → 换签名重试一次（feasibility §5.4）
func TestUpstream403Refresh(t *testing.T) {
	data := make([]byte, 1<<20)
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	cdn.fail403.Store(true)
	p := make([]byte, 1000)
	if _, err := u.ReadAt(p, 0); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("应报 403 错误，got %v", err)
	}
	if cdn.requests.Load() != 2 {
		t.Errorf("403 后应重试 1 次（共 2 次请求），实际 %d", cdn.requests.Load())
	}
}

// TestUpstream403ThenRecover 403 一次后恢复：第二次（换签名后）成功
func TestUpstream403ThenRecover(t *testing.T) {
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i % 7)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	cdn.fail403.Store(true)
	cdn.recoverAfter1.Store(true) // 第一次 403，之后正常
	p := make([]byte, 100)
	n, err := u.ReadAt(p, 500)
	if err != nil || n != 100 {
		t.Fatalf("403 后应换签名恢复: n=%d err=%v", n, err)
	}
	if p[0] != data[500] {
		t.Error("恢复后内容不符")
	}
	if cdn.requests.Load() != 2 {
		t.Errorf("应恰好 2 次请求（403 + 重试成功），实际 %d", cdn.requests.Load())
	}
}

// TestUpstream200IgnoreRange 200 分级（I10）：小偏移丢弃后继续；大偏移直接失败
func TestUpstream200IgnoreRange(t *testing.T) {
	data := make([]byte, 1<<20)
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()
	cdn.serve200 = true

	// 小偏移（≤ 2 MiB）：丢弃到偏移后返回内容
	p := make([]byte, 100)
	n, err := u.ReadAt(p, 5000)
	if err != nil || n != 100 {
		t.Fatalf("小偏移丢弃读取: n=%d err=%v", n, err)
	}
	if p[0] != data[5000] {
		t.Error("丢弃后内容不符")
	}

	// 大偏移：直接失败（ErrRangeNotSupported → webdav 502）
	big := make([]byte, 100)
	if _, err := u.ReadAt(big, 10<<20); err == nil {
		t.Error("大偏移 200 应失败")
	}
}

// TestUpstream416 I2：off 超过文件长度时服务端返回 416（bytes */N）——
// 按 io.ReaderAt 语义应返回 (0, io.EOF)，而非报错
func TestUpstream416(t *testing.T) {
	data := make([]byte, 1000)
	u, _, _ := newTestUpstream(t, data, "")
	defer u.Close()
	p := make([]byte, 100)
	n, err := u.ReadAt(p, 5000)
	if err != io.EOF || n != 0 {
		t.Errorf("越界读应返回 (0, io.EOF)，got n=%d err=%v", n, err)
	}
}

// TestUpstreamExpiryRefresh 签名临近过期时主动刷新（Expires 参数驱动）
func TestUpstreamExpiryRefresh(t *testing.T) {
	data := make([]byte, 1000)
	// 过期时间在未来 30 秒内 → 触发主动刷新（-60s 阈值）
	u, _, drv := newTestUpstream(t, data, fmt.Sprintf("%d", time.Now().Add(30*time.Second).Unix()))
	defer u.Close()

	// 首次构造后 ensureFreshURL 会因临期而刷新
	if err := u.ensureFreshURL(context.Background()); err != nil {
		t.Fatalf("ensureFreshURL: %v", err)
	}
	if drv.linkCalls.Load() < 2 {
		t.Errorf("临期签名应主动刷新（Link 至少 2 次），实际 %d", drv.linkCalls.Load())
	}
}

// TestUpstreamCancelNoRefresh E（RV-2026-11-18-01）：客户端断开/取消
// 不得触发换签名重试——linkCalls 不增加，错误直接返回 context.Canceled
func TestUpstreamCancelNoRefresh(t *testing.T) {
	data := make([]byte, 3<<20)
	cdn := &rangeCDN{data: data}
	ts := httptest.NewServer(cdn)
	t.Cleanup(ts.Close)
	drv := &fakeURLDriver{baseURL: ts.URL}
	drv.files = map[string][]byte{"backup/_mc/o/xx.bin": data}

	ctx, cancel := context.WithCancel(context.Background())
	u, err := NewUpstream(ctx, drv, "backup/_mc/o/xx.bin", &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewUpstream: %v", err)
	}
	defer u.Close()
	if calls := drv.linkCalls.Load(); calls != 1 {
		t.Fatalf("构造后 Link 应为 1 次，实际 %d", calls)
	}

	cancel()
	p := make([]byte, 1000)
	if _, err := u.ReadAt(p, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后应返回 context.Canceled，got %v", err)
	}
	if calls := drv.linkCalls.Load(); calls != 1 {
		t.Errorf("取消后不得触发换签名 Link（E），实际 %d 次", calls)
	}
}

// TestUpstreamChunkCrossingWindow U1：以真实块长（1 MiB+16）连续读 8 块，
// 断言每块完整、内容正确——跨窗口（4 MiB）读取不得短读误报「截断」
func TestUpstreamChunkCrossingWindow(t *testing.T) {
	chunkLen := DefaultChunkSize + TagSize // 1,048,592
	data := make([]byte, 10<<20)           // 10 MiB
	for i := range data {
		data[i] = byte(i % 251)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	for i := 0; i < 8; i++ {
		off := int64(i) * int64(chunkLen)
		p := make([]byte, chunkLen)
		n, err := u.ReadAt(p, off)
		if err != nil && err != io.EOF {
			t.Fatalf("块 %d 读取失败: %v", i, err)
		}
		if n != chunkLen {
			t.Fatalf("块 %d 短读: %d/%d（U1 回归）", i, n, chunkLen)
		}
		for j := range p {
			if p[j] != byte((off+int64(j))%251) {
				t.Fatalf("块 %d 内容不符 at %d", i, j)
			}
		}
	}
	// 8 块 ≈ 2 个 4 MiB 窗口 + 64 字节错位（每 4 块边界跨一次）→ 3 次请求
	if reqs := cdn.requests.Load(); reqs != 3 {
		t.Errorf("请求次数 = %d, want 3（窗口 4 MiB，跨窗口续拉）", reqs)
	}
}

// TestUpstreamJumpThenSequential U2：随机跳跃后预读不失效——后续顺序读仍走缓冲
func TestUpstreamJumpThenSequential(t *testing.T) {
	chunkLen := DefaultChunkSize + TagSize
	data := make([]byte, 56<<20) // 56 MiB（覆盖 50 MiB 跳跃）
	for i := range data {
		data[i] = byte(i % 199)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	// 建立第一个缓冲
	p := make([]byte, 1000)
	if _, err := u.ReadAt(p, 2<<20); err != nil {
		t.Fatalf("ReadAt 2M: %v", err)
	}
	// 跳跃到 50 MiB（随机单块 → 替换缓冲，U2 修复）
	if _, err := u.ReadAt(p, 50<<20); err != nil {
		t.Fatalf("ReadAt 50M: %v", err)
	}
	before := cdn.requests.Load()

	// 连续读 3 块：应从新缓冲顺序延续（每窗口一次请求）
	off := int64(50<<20) + int64(chunkLen)
	for i := 0; i < 3; i++ {
		q := make([]byte, chunkLen)
		n, err := u.ReadAt(q, off)
		if err != nil && err != io.EOF {
			t.Fatalf("块 %d: %v", i, err)
		}
		if n != chunkLen {
			t.Fatalf("块 %d 短读: %d/%d", i, n, chunkLen)
		}
		if q[0] != byte(off%199) {
			t.Fatalf("块 %d 内容不符", i)
		}
		off += int64(chunkLen)
	}
	// 跳跃后 3 个连续块只应触发 1 次窗口请求（缓冲已重建）
	if reqs := cdn.requests.Load() - before; reqs != 1 {
		t.Errorf("跳跃后连续读请求数 = %d, want 1（U2：预读应已恢复）", reqs)
	}
}

// TestUpstream403MidBuffer P4①：403 发生在顺序缓冲连续读中途——换签名后恢复
func TestUpstream403MidBuffer(t *testing.T) {
	data := make([]byte, 10<<20)
	for i := range data {
		data[i] = byte(i % 131)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	// 建立缓冲（首读）
	p := make([]byte, 1000)
	if _, err := u.ReadAt(p, 0); err != nil {
		t.Fatalf("首读: %v", err)
	}
	// 下一次请求 403 一次
	cdn.failNext.Store(true)
	// 读缓冲之外的块：触发新请求 → 403 → 换签名重试 → 成功
	q := make([]byte, 1000)
	before := cdn.requests.Load()
	if _, err := u.ReadAt(q, 6<<20); err != nil {
		t.Fatalf("缓冲中途 403 应恢复: %v", err)
	}
	if q[0] != byte((int64(6<<20))%131) {
		t.Error("恢复后内容不符")
	}
	if delta := cdn.requests.Load() - before; delta != 2 {
		t.Errorf("403 后应恰好重试 1 次（2 个请求），实际 %d", delta)
	}
}

// TestUpstreamContentRangeMismatch P4③：Content-Range 与请求区间不符 → 换签名重试
func TestUpstreamContentRangeMismatch(t *testing.T) {
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i % 97)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	cdn.mismatchNext.Store(true) // 第一次响应 Content-Range 错位
	p := make([]byte, 500)
	before := cdn.requests.Load()
	n, err := u.ReadAt(p, 1000)
	if err != nil || n != 500 {
		t.Fatalf("Content-Range 不符应换签名恢复: n=%d err=%v", n, err)
	}
	if p[0] != byte(1000%97) {
		t.Error("恢复后内容不符")
	}
	if delta := cdn.requests.Load() - before; delta != 2 {
		t.Errorf("应恰好 2 次请求（错位 + 换签名重试），实际 %d", delta)
	}
}

// TestUpstreamTruncatedBodyRetries I1：206 短 body 且未到文件尾 = 传输截断 → 换签名重试成功
func TestUpstreamTruncatedBodyRetries(t *testing.T) {
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i % 61)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()

	cdn.truncateNext.Store(true) // 第一次响应截断
	p := make([]byte, 1000)
	before := cdn.requests.Load()
	n, err := u.ReadAt(p, 5000)
	if err != nil {
		t.Fatalf("截断应换签名重试成功: %v", err)
	}
	if n != 1000 || p[0] != byte(5000%61) {
		t.Errorf("重试后内容不符: n=%d", n)
	}
	if delta := cdn.requests.Load() - before; delta != 2 {
		t.Errorf("应恰好 2 次请求（截断 + 换签名重试），实际 %d", delta)
	}
}

// TestUpstreamUnknownTotal P7：Content-Range 总额未知（bytes a-b/*）可正常读取
func TestUpstreamUnknownTotal(t *testing.T) {
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i % 43)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()
	cdn.unknownTotal.Store(true)

	p := make([]byte, 1000)
	n, err := u.ReadAt(p, 3000)
	if err != nil {
		t.Fatalf("总额未知应可读取: %v", err)
	}
	if n != 1000 || p[0] != byte(3000%43) {
		t.Errorf("内容不符: n=%d", n)
	}
}

// TestUpstreamShortWindowContinuation P9：CDN 合法返回短窗口时自动续拉，
// 1 MiB+16 的块读仍完整返回
func TestUpstreamShortWindowContinuation(t *testing.T) {
	chunkLen := DefaultChunkSize + TagSize
	data := make([]byte, 4<<20)
	for i := range data {
		data[i] = byte(i % 101)
	}
	u, cdn, _ := newTestUpstream(t, data, "")
	defer u.Close()
	cdn.shortWindow.Store(true) // 每次最多 128 KiB 合法短窗口

	p := make([]byte, chunkLen)
	before := cdn.requests.Load()
	n, err := u.ReadAt(p, 0)
	if err != nil && err != io.EOF {
		t.Fatalf("短窗口续拉读取: %v", err)
	}
	if n != chunkLen {
		t.Fatalf("短读: %d/%d", n, chunkLen)
	}
	if p[0] != 0 || p[chunkLen-1] != byte((chunkLen-1)%101) {
		t.Error("内容不符")
	}
	// 128 KiB 窗口 → 约 9 次请求续拉
	if reqs := cdn.requests.Load() - before; reqs < 2 {
		t.Errorf("应发生多次续拉请求，实际 %d", reqs)
	}
}

// TestParseContentRange 严格解析 Content-Range 并校验边界：
// 不能只检查起始偏移；end >= start，已知总长时 end < total，避免畸形头被当作完整性证据。
func TestParseContentRange(t *testing.T) {
	valid := []struct {
		h                 string
		start, end, total int64
	}{
		{"bytes 0-9/10", 0, 9, 10},
		{"bytes 5-9/10", 5, 9, 10},
		{"bytes 0-9/*", 0, 9, -1},
		{"bytes 0-0/1", 0, 0, 1},
		{" bytes 0-9/10 ", 0, 9, 10},
	}
	for _, tc := range valid {
		s, e, total, ok := parseContentRange(tc.h)
		if !ok || s != tc.start || e != tc.end || total != tc.total {
			t.Errorf("parseContentRange(%q) = (%d,%d,%d,%v)，期望 (%d,%d,%d,true)",
				tc.h, s, e, total, ok, tc.start, tc.end, tc.total)
		}
	}
	invalid := []string{
		"bytes 0-9/9",   // end >= total
		"bytes 10-9/20", // end < start
		"bytes -1-9/20", // 负起始
		"bytes */10",    // 416 格式，不是 206
		"bytes 0-9/10extra",
		"bytes 0-9",
		"Bytes 0-9/10",
		"",
	}
	for _, h := range invalid {
		if s, e, total, ok := parseContentRange(h); ok {
			t.Errorf("parseContentRange(%q) 应失败，got (%d,%d,%d)", h, s, e, total)
		}
	}
}

func TestParseUnsatisfiedRange(t *testing.T) {
	for _, tc := range []struct {
		h     string
		total int64
		ok    bool
	}{
		{"bytes */123", 123, true},
		{"bytes */0", 0, true},
		{" bytes */10 ", 10, true},
		{"bytes */x", 0, false},
		{"bytes */*", 0, false},
		{"bytes */-1", 0, false},
		{"bytes 0-9/10", 0, false},
		{"", 0, false},
	} {
		total, ok := parseUnsatisfiedRange(tc.h)
		if ok != tc.ok || total != tc.total {
			t.Errorf("parseUnsatisfiedRange(%q) = (%d,%v)，期望 (%d,%v)", tc.h, total, ok, tc.total, tc.ok)
		}
	}
}

// TestParseStrongETag 完整 HTTP ETag 语法：仅 DQUOTE *etagc DQUOTE 为有效强 ETag；
// 弱 ETag / Last-Modified / 缺失 / 畸形一律不认可。
func TestParseStrongETag(t *testing.T) {
	for _, h := range []string{`"abc"`, `"!~"`, `""`, `"a\\b"`, `"汉字"`, ` "abc" `} {
		if got, ok := parseStrongETag(h); !ok || got != strings.TrimSpace(h) {
			t.Errorf("parseStrongETag(%q) 应认可，got (%q,%v)", h, got, ok)
		}
	}
	for _, h := range []string{
		`W/"abc"`, `w/"abc"`, `abc`, `"abc`, `abc"`, `"a b"`, `"a"b"`, `"a","b"`,
		"\"a\x7fb\"", "\"a\x00b\"", "\"a\x1fb\"", "",
	} {
		if got, ok := parseStrongETag(h); ok {
			t.Errorf("parseStrongETag(%q) 不应认可，got %q", h, got)
		}
	}
}

// TestUpstreamIntegritySnapshot 完整性快照：总长度/强 ETag/数据响应计数/冲突状态，
// 只统计成功接收的 206 数据响应；快照一次性读取。
func TestUpstreamIntegritySnapshot(t *testing.T) {
	t.Run("single_no_etag", func(t *testing.T) {
		data := make([]byte, 1000)
		u, _, _ := newTestUpstream(t, data, "")
		defer u.Close()
		p := make([]byte, 100)
		if _, err := u.ReadAt(p, 0); err != nil {
			t.Fatal(err)
		}
		s := u.Integrity()
		if !s.TotalKnown || s.Total != int64(len(data)) || s.DataResps != 1 || !s.VersionOK || s.Conflict {
			t.Fatalf("快照不符: %+v", s)
		}
	})

	t.Run("multi_same_strong_etag", func(t *testing.T) {
		data := make([]byte, 300<<10)
		for i := range data {
			data[i] = byte(i % 13)
		}
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.shortWindow.Store(true)
		cdn.etagVal.Store(`"v1"`)
		p := make([]byte, len(data))
		n, err := u.ReadAt(p, 0)
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		if n != len(data) || !bytes.Equal(p, data) {
			t.Fatalf("读取不符: n=%d err=%v", n, err)
		}
		s := u.Integrity()
		if s.DataResps < 2 || !s.TotalKnown || s.Total != int64(len(data)) || !s.VersionOK || s.Conflict {
			t.Fatalf("多响应同强 ETag 快照不符: %+v", s)
		}
	})

	t.Run("multi_conflict_strong_etag", func(t *testing.T) {
		data := make([]byte, 300<<10)
		for i := range data {
			data[i] = byte(i % 17)
		}
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.shortWindow.Store(true)
		cdn.etagVal.Store(`"v1"`)
		cdn.etagAfterFirst.Store(`"v2"`) // 同长度、不同强 ETag
		p := make([]byte, len(data))
		n, err := u.ReadAt(p, 0)
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		if n != len(data) || !bytes.Equal(p, data) {
			t.Fatalf("读取不符: n=%d err=%v", n, err)
		}
		s := u.Integrity()
		if !s.Conflict || s.VersionOK || s.DataResps < 2 || s.Total != int64(len(data)) {
			t.Fatalf("强 ETag 冲突快照不符: %+v", s)
		}
	})

	t.Run("multi_weak_etag_unconfirmed", func(t *testing.T) {
		data := make([]byte, 300<<10)
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.shortWindow.Store(true)
		cdn.etagVal.Store(`W/"v1"`) // 弱 ETag 即使全相同也不得作为版本证明
		p := make([]byte, len(data))
		_, _ = u.ReadAt(p, 0)
		s := u.Integrity()
		if s.DataResps < 2 || s.Conflict || s.VersionOK {
			t.Fatalf("弱 ETag 多响应应版本无法确认: %+v", s)
		}
	})

	t.Run("failed_retry_not_counted", func(t *testing.T) {
		data := make([]byte, 1000)
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.failNext.Store(true) // 第一次 403（错误响应，不计数据响应）
		cdn.etagVal.Store(`"v1"`)
		p := make([]byte, 100)
		if _, err := u.ReadAt(p, 0); err != nil {
			t.Fatal(err)
		}
		s := u.Integrity()
		if s.DataResps != 1 || !s.VersionOK || s.Conflict {
			t.Fatalf("失败/重试响应不应计入数据响应: %+v", s)
		}
	})

	t.Run("total_conflict", func(t *testing.T) {
		data := make([]byte, 300<<10)
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.shortWindow.Store(true)
		cdn.totalAfterFirst.Store(int64(len(data) + 100)) // 第二次响应总长矛盾
		p := make([]byte, len(data))
		if _, err := u.ReadAt(p, 0); !errors.Is(err, driver.ErrUpstream) {
			t.Fatalf("总长矛盾应按上游错误返回，got %v", err)
		}
		s := u.Integrity()
		if !s.Conflict || s.TotalKnown != true || s.Total != int64(len(data)) {
			t.Fatalf("总长矛盾快照不符: %+v", s)
		}
	})

	t.Run("200_ignore_range_unreliable", func(t *testing.T) {
		data := make([]byte, 1000)
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.serve200 = true
		p := make([]byte, 100)
		if _, err := u.ReadAt(p, 0); err != nil {
			t.Fatal(err)
		}
		s := u.Integrity()
		if s.TotalKnown || s.VersionOK || s.DataResps != 0 {
			t.Fatalf("200 兜底路径应为总长未知/版本无法确认/不计数据响应: %+v", s)
		}
	})

	t.Run("416_records_total_not_data_response", func(t *testing.T) {
		data := make([]byte, 1000)
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.unknownTotal.Store(true)
		p := make([]byte, 10)
		if _, err := u.ReadAt(p, 0); err != nil {
			t.Fatal(err)
		}
		s := u.Integrity()
		if s.TotalKnown {
			t.Fatalf("总额未知的 206 不应记录总长: %+v", s)
		}
		// 越界读 → 416 bytes */1000 → EOF，并记录总长；416 不计数据响应
		if n, err := u.ReadAt(p, 1000); n != 0 || err != io.EOF {
			t.Fatalf("416 应返回 EOF，got n=%d err=%v", n, err)
		}
		s = u.Integrity()
		if !s.TotalKnown || s.Total != 1000 || s.DataResps != 1 || s.Conflict || !s.VersionOK {
			t.Fatalf("416 后快照不符: %+v", s)
		}
	})
}

// TestUpstreamStrict206BodyLength 审核 P1：206 响应体长度必须严格等于 Content-Range 声明；
// Content-Range 结束位置不得超过本次请求范围；不合格响应按上游错误处理，
// 不得计入成功数据响应、不得把未覆盖字节发布给调用方。
func TestUpstreamStrict206BodyLength(t *testing.T) {
	t.Run("extra_body_byte_rejected", func(t *testing.T) {
		data := make([]byte, 5<<20)
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.extraByteAlways.Store(true) // 每次 206 在声明区间外多发 1 字节

		p := make([]byte, 100)
		before := cdn.requests.Load()
		n, err := u.ReadAt(p, 0)
		if !errors.Is(err, driver.ErrUpstream) {
			t.Fatalf("响应体多于 Content-Range 应报上游错误，got n=%d err=%v", n, err)
		}
		if n != 0 {
			t.Fatalf("不合格响应不得返回任何字节，got n=%d", n)
		}
		if cdn.requests.Load()-before < 2 {
			t.Errorf("应换签名重试一次，实际请求数 %d", cdn.requests.Load()-before)
		}
		s := u.Integrity()
		if s.DataResps != 0 || s.TotalKnown || s.Conflict {
			t.Fatalf("不合格 206 不得计入数据响应/记录总长: %+v", s)
		}
	})

	t.Run("content_range_end_beyond_request_rejected", func(t *testing.T) {
		data := make([]byte, 10<<20)
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		// 先做一次顺序读建立 4 MiB 缓冲（首个成功数据响应）
		seed := make([]byte, 1)
		if _, err := u.ReadAt(seed, 0); err != nil {
			t.Fatal(err)
		}
		before := u.Integrity()
		if before.DataResps != 1 || !before.TotalKnown {
			t.Fatalf("前置读取快照不符: %+v", before)
		}
		// 9 MiB 处随机读仅请求 100 字节；让 CDN 把 Content-Range 结束位置多扩 100 字节
		cdn.expandEnd.Store(100)
		p := make([]byte, 100)
		for i := range p {
			p[i] = 0xAA
		}
		n, err := u.ReadAt(p, 9<<20)
		if !errors.Is(err, driver.ErrUpstream) {
			t.Fatalf("Content-Range 超出请求范围应报上游错误，got n=%d err=%v", n, err)
		}
		if n != 0 {
			t.Fatalf("越界声明响应不得返回字节，got n=%d", n)
		}
		for i := range p {
			if p[i] != 0xAA {
				t.Fatalf("越界声明响应不得把数据复制给调用方（p[%d]=%#x）", i, p[i])
			}
		}
		after := u.Integrity()
		if after.DataResps != before.DataResps || after.Conflict {
			t.Fatalf("超出请求范围的 206 不得计入数据响应/触发冲突: before=%+v after=%+v", before, after)
		}
	})

	t.Run("legal_short_window_still_works", func(t *testing.T) {
		data := make([]byte, 300<<10)
		for i := range data {
			data[i] = byte(i % 29)
		}
		u, cdn, _ := newTestUpstream(t, data, "")
		defer u.Close()
		cdn.shortWindow.Store(true) // 合法短窗口：声明长度与实际 body 完全一致
		p := make([]byte, len(data))
		n, err := u.ReadAt(p, 0)
		if err != nil && err != io.EOF {
			t.Fatalf("合法短窗口应可续读: %v", err)
		}
		if n != len(data) || !bytes.Equal(p, data) {
			t.Fatalf("短窗口续读内容不符: n=%d", n)
		}
		// 无 ETag 的多响应按方案为“版本无法确认”，但读取成功、无冲突、总长已知
		if s := u.Integrity(); s.DataResps < 2 || s.Conflict || !s.TotalKnown || s.Total != int64(len(data)) {
			t.Fatalf("合法短窗口快照不符: %+v", s)
		}
	})
}
