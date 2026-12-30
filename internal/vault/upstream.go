package vault

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"mini-cloud/internal/driver"
	"mini-cloud/internal/model"
)

// ============================================================
// 云盘上游取数层（Phase 1）
// 契约（P9/design §4.1）：
//   ① 预读/缓冲窗口 4 MiB；② 相邻 ReadAt 偏移差 ≤ 窗口视为顺序（命中缓冲不请求）；
//   ③ 反向 Seek/跨块跳跃/换签名后缓冲立即失效（单块读取也写入缓冲，保证后续顺序读延续）；
//   ④ 缓冲内存计入 max_streams 账（每流 = 窗口 4 MiB + 解密块 2 MiB = 6 MiB）。
// 403 刷新（feasibility §5.4）：失效旧 URL → 重新 Link → 重试一次 → 仍失败报错（webdav 映射 502）。
// ctx 传导（I6）：使用 Link 时的请求 ctx（baseCtx），客户端断开即取消上游请求。
//
// 串行契约（U4 方案 a）：Upstream 非并发安全——DecryptReader 由单 goroutine 使用
// （http.ServeContent 契约），并发只发生在不同实例之间；因此无需单飞锁，
// 所有共享状态写入均在 mu 内完成。
// ============================================================

const (
	// StreamWindow 顺序读缓冲窗口（P9：4–8 MiB，取 4 MiB）
	StreamWindow = 4 << 20
	// MaxDiscard 上游忽略 Range 时允许的流式丢弃上限（I10：≤ 2 MiB）
	MaxDiscard = 2 << 20
	// MaxURLTTL URL 缓存 TTL 上限（feasibility §5.4：min(10min, expires-now-60s)）
	MaxURLTTL = 10 * time.Minute
)

// ErrRangeNotSupported 上游不支持 Range（I10：两次 200 后且偏移超限；webdav 经 driver.ErrUpstream 映射 502）
var ErrRangeNotSupported = fmt.Errorf("%w: 上游不支持 Range", driver.ErrUpstream)

// errRangeInvalid 416：区间无效（P2：不触发换签名）
var errRangeInvalid = errors.New("vault upstream: 416 区间无效")

// errIgnoredRange 上游忽略 Range（200；触发换签名重试，两次后按 I10 分级）
var errIgnoredRange = errors.New("vault upstream: 上游忽略 Range（200）")

// parseURLExpiry 从签名 URL 解析绝对过期时间（feasibility §5.1；不写死 TTL，以查询参数为准）：
//   - 天翼：Expires=<unix 秒>（13 位毫秒除以 1000）
//   - 移动：X-Amz-Date + X-Amz-Expires（相对秒）
func parseURLExpiry(u *url.URL) (time.Time, bool) {
	q := u.Query()
	if v := q.Get("Expires"); v != "" {
		if sec, err := strconv.ParseInt(v, 10, 64); err == nil {
			if sec > 1e12 {
				sec /= 1000
			}
			return time.Unix(sec, 0), true
		}
	}
	if dateStr := q.Get("X-Amz-Date"); dateStr != "" {
		if expiresStr := q.Get("X-Amz-Expires"); expiresStr != "" {
			if date, err := time.Parse("20060102T150405Z", dateStr); err == nil {
				if rel, err := strconv.Atoi(expiresStr); err == nil {
					return date.Add(time.Duration(rel) * time.Second), true
				}
			}
		}
	}
	return time.Time{}, false
}

// Upstream 云盘对象的随机读取上游（URL 自管 + 顺序缓冲 + 403 刷新）
type Upstream struct {
	drv     driver.Driver // raw：对象路径的 Link（URL）
	objPath string        // 挂载内对象路径（backup/_mc/o/...）
	httpc   *http.Client
	baseCtx context.Context // Link 时的请求 ctx：客户端断开即取消上游请求

	mu        sync.Mutex // 保护全部共享状态（U4：写入均在锁内）
	linkURL   string
	linkHdr   http.Header
	expiresAt time.Time

	// 顺序读缓冲（P9 契约①②③；U2：单块读取也写入缓冲）
	buf      []byte
	bufStart int64
	bufEnd   int64

	closed bool

	// 完整性核对状态（mu 保护；跨 refreshURL 重签保留）。
	// 只统计成功接收并通过截断检查的 206 数据响应（416/丢弃重试/错误响应不计）。
	total          int64
	totalKnown     bool
	dataResps      int
	strongETag     string
	strongETagSeen bool // 是否已见过有效强 ETag（强 ETag 可为 ""，不能用字符串判空）
	etagInvalid    bool // 某个数据响应缺 ETag / 弱 ETag / 畸形
	conflict       bool // 总长度矛盾或有效强 ETag 不一致
	unreliable     bool // 走过 HTTP 200 忽略 Range 兜底路径（无可信总长/版本信息）
}

// upstreamIntegrity 一次清单读取的完整性快照（同一把锁内一次性拷贝）。
type upstreamIntegrity struct {
	Total      int64
	TotalKnown bool
	DataResps  int
	VersionOK  bool // 版本可确认：单数据响应，或多响应全部提供相同有效强 ETag
	Conflict   bool // 总长度矛盾或有效强 ETag 不一致
}

// Integrity 返回完整性状态快照：全部字段在同一把 mu 内读取，避免得到混合状态。
func (u *Upstream) Integrity() upstreamIntegrity {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := upstreamIntegrity{
		Total:      u.total,
		TotalKnown: u.totalKnown,
		DataResps:  u.dataResps,
		Conflict:   u.conflict,
	}
	if u.unreliable {
		s.VersionOK = false // 200 兜底路径无可信总长/版本信息（认证失败归 A 类）
	} else if u.dataResps <= 1 {
		s.VersionOK = true // 单数据响应不存在多 Range 拼接问题
	} else {
		s.VersionOK = !u.conflict && u.strongETagSeen && !u.etagInvalid
	}
	return s
}

var (
	reContentRange            = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+|\*)$`)
	reContentRangeUnsatisfied = regexp.MustCompile(`^bytes \*/(\d+)$`)
)

// parseContentRange 严格解析 206 的 Content-Range 并校验边界：
// start >= 0、end >= start；已知总长时 end < total。total=-1 表示总额未知。
func parseContentRange(h string) (start, end, total int64, ok bool) {
	m := reContentRange.FindStringSubmatch(strings.TrimSpace(h))
	if m == nil {
		return 0, 0, 0, false
	}
	var err1, err2 error
	start, err1 = strconv.ParseInt(m[1], 10, 64)
	end, err2 = strconv.ParseInt(m[2], 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return 0, 0, 0, false
	}
	total = -1
	if m[3] != "*" {
		t, err := strconv.ParseInt(m[3], 10, 64)
		if err != nil || t < 0 || end >= t {
			return 0, 0, 0, false
		}
		total = t
	}
	return start, end, total, true
}

// parseUnsatisfiedRange 严格解析 416 的 Content-Range: bytes */total。
func parseUnsatisfiedRange(h string) (int64, bool) {
	m := reContentRangeUnsatisfied.FindStringSubmatch(strings.TrimSpace(h))
	if m == nil {
		return 0, false
	}
	t, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || t < 0 {
		return 0, false
	}
	return t, true
}

// parseStrongETag 按 RFC 9110 entity-tag 语法判断“有效强 ETag”：
// 必须为 DQUOTE *etagc DQUOTE（不带 W/ 弱前缀；etagc = %x21 / %x23-7E / obs-text）。
// 弱 ETag、Last-Modified、缺失或畸形值均返回 false（不作为版本证明）。
func parseStrongETag(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return "", false
	}
	for i := 1; i < len(v)-1; i++ {
		c := v[i]
		if c == 0x21 || (c >= 0x23 && c <= 0x7E) || c >= 0x80 {
			continue
		}
		return "", false
	}
	return v, true
}

// recordDataResponseLocked 记录一个成功接收并通过截断检查的 206 数据响应（调用方持 mu）。
// 总长度矛盾立即按上游错误返回；有效强 ETag 不一致只记冲突标记（读取继续，
// 以便最终成功解析时仍由上层按冲突而非内容结果处置——冲突优先于后续解析结果）。
func (u *Upstream) recordDataResponseLocked(crTotal int64, etagHeader string) error {
	if crTotal >= 0 {
		if u.totalKnown && u.total != crTotal {
			u.conflict = true
			return fmt.Errorf("vault upstream: 对象总长度不一致（%d vs %d）: %w", u.total, crTotal, driver.ErrUpstream)
		}
		u.total = crTotal
		u.totalKnown = true
	}
	u.dataResps++
	if strong, ok := parseStrongETag(etagHeader); ok {
		if !u.strongETagSeen {
			u.strongETag = strong
			u.strongETagSeen = true
		} else if u.strongETag != strong {
			u.conflict = true
		}
	} else {
		u.etagInvalid = true
	}
	return nil
}

// recordTotalLocked 记录 416 给出的对象总长度（调用方持 mu）；矛盾按上游错误返回。
func (u *Upstream) recordTotalLocked(total int64) error {
	if u.totalKnown && u.total != total {
		u.conflict = true
		return fmt.Errorf("vault upstream: 对象总长度不一致（%d vs %d）: %w", u.total, total, driver.ErrUpstream)
	}
	u.total = total
	u.totalKnown = true
	return nil
}

// NewUpstream 获取对象的上游（raw.Link 取签名 URL）。
// 信号量必须由调用方在 raw.Link 之前获取（P21）。
func NewUpstream(ctx context.Context, drv driver.Driver, objPath string, httpc *http.Client) (*Upstream, error) {
	u := &Upstream{drv: drv, objPath: objPath, httpc: httpc, baseCtx: ctx}
	if err := u.refreshURL(ctx, nil); err != nil {
		return nil, err
	}
	return u, nil
}

// NewUpstreamWithLink 用已获取的 Link 构造上游（P1：loadRoot 已调用过一次 Link，避免重复）
func NewUpstreamWithLink(ctx context.Context, drv driver.Driver, objPath string, link *model.Link, httpc *http.Client) (*Upstream, error) {
	u := &Upstream{drv: drv, objPath: objPath, httpc: httpc, baseCtx: ctx}
	if err := u.refreshURL(ctx, link); err != nil {
		return nil, err
	}
	return u, nil
}

// refreshURL 重新 Link 获取签名 URL（调用方需持锁）
func (u *Upstream) refreshURL(ctx context.Context, link *model.Link) error {
	if link == nil {
		var err error
		link, err = u.drv.Link(ctx, u.objPath)
		if err != nil {
			return fmt.Errorf("vault upstream: 获取签名失败: %w", err)
		}
	}
	if link.URL == "" {
		return fmt.Errorf("vault upstream: 驱动未返回签名 URL（%s）", u.objPath)
	}
	parsed, err := url.Parse(link.URL)
	if err != nil {
		return fmt.Errorf("vault upstream: 签名 URL 解析失败: %w", err)
	}
	exp, ok := parseURLExpiry(parsed)
	if !ok {
		exp = time.Now().Add(MaxURLTTL) // 无法解析：保守 TTL
	}
	u.linkURL = link.URL
	u.linkHdr = link.Header
	u.expiresAt = exp
	u.buf = nil // 签名变了：旧缓冲作废（P9 契约③）
	u.bufStart, u.bufEnd = 0, 0
	return nil
}

// urlTTL 剩余有效缓存时间（feasibility §5.4）
func (u *Upstream) urlTTL() time.Duration {
	remain := time.Until(u.expiresAt) - 60*time.Second
	if remain > MaxURLTTL {
		remain = MaxURLTTL
	}
	if remain < time.Second {
		return time.Second
	}
	return remain
}

// ensureFreshURL 签名临近过期时刷新（调用方串行，U4a）
func (u *Upstream) ensureFreshURL(ctx context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if time.Now().Before(u.expiresAt.Add(-60 * time.Second)) {
		return nil
	}
	if err := u.refreshURL(ctx, nil); err != nil {
		return fmt.Errorf("vault upstream: 刷新签名失败: %v: %w", err, driver.ErrUpstream) // P8
	}
	slog.Info("vault upstream: 签名已刷新", "obj", u.objPath, "ttl", u.urlTTL())
	return nil
}

// ReadAt 随机读取密文。
// U1 修复：跨窗口读取内部循环补齐——缓冲耗尽时按顺序续拉，直到填满 p 或到达 EOF；
// 短读必须带 io.EOF（io.ReaderAt 契约）。
func (u *Upstream) ReadAt(p []byte, off int64) (int, error) {
	total := 0
	for total < len(p) {
		n, err := u.readOnce(p[total:], off+int64(total))
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.EOF
		}
	}
	return total, nil
}

// readOnce 单次读取：完整覆盖走缓冲；否则顺序大段或随机单块
func (u *Upstream) readOnce(p []byte, off int64) (int, error) {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return 0, fmt.Errorf("vault upstream: 已关闭")
	}
	// U1：仅当缓冲完整覆盖 p 才直接返回（避免跨窗口短读）
	if len(u.buf) > 0 && off >= u.bufStart && off+int64(len(p)) <= u.bufEnd {
		rel := off - u.bufStart
		n := copy(p, u.buf[rel:])
		u.mu.Unlock()
		return n, nil
	}
	// 顺序判定（P9 契约②；U2：单块也写缓冲后，随机读会替换缓冲，后续读自然延续）
	sequential := len(u.buf) == 0 || (off >= u.bufStart && off <= u.bufEnd+StreamWindow)
	u.mu.Unlock()

	if sequential {
		return u.fetchRange(p, off, StreamWindow)
	}
	return u.fetchRange(p, off, len(p))
}

// fetchRange 发 Range 请求；失败（403/网络/Content-Range 不符/200）→ 换签名重试一次（P1 对齐 I10）。
// 416 直接返回不换签名（P2）。
func (u *Upstream) fetchRange(p []byte, off int64, length int) (int, error) {
	ctx := u.baseCtx
	if ctx.Err() != nil {
		// E（RV-2026-11-18-01）：入口即断——不换签、不重试
		return 0, ctx.Err()
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := u.ensureFreshURL(ctx); err != nil {
			return 0, err
		}
		n, err := u.doRange(ctx, p, off, length)
		if err == nil || err == io.EOF {
			// io.EOF = 对象末尾的正常短读（如 manifest 小于窗口），不是失败
			return n, err
		}
		if ctx.Err() != nil {
			// E（RV-2026-11-18-01）：客户端断开/取消——不换签、不重试，直接返回。
			// 播放器 seek/取消≠上游异常，重试只会白调云盘 API 并刷 WARN 日志。
			return 0, ctx.Err()
		}
		lastErr = err
		if errors.Is(err, errRangeInvalid) {
			return 0, err // 416：偏移越界，换签名无意义
		}
		if errors.Is(err, errIgnoredRange) && attempt == 1 {
			// I10 分级：两次 200（换签名仍无效）——≤2 MiB 丢弃后继续，否则 502
			if off > MaxDiscard {
				return 0, ErrRangeNotSupported
			}
			return u.discardServe(ctx, p, off)
		}
		if attempt == 1 {
			break
		}
		u.mu.Lock()
		u.buf = nil
		u.bufStart, u.bufEnd = 0, 0
		refErr := u.refreshURL(ctx, nil)
		u.mu.Unlock()
		if refErr != nil {
			return 0, lastErr
		}
		slog.Warn("vault upstream: 上游异常，已换签名重试", "obj", u.objPath, "err", err)
	}
	return 0, lastErr
}

// doRange 单次 Range 请求（I10 异常分支表）
func (u *Upstream) doRange(ctx context.Context, p []byte, off int64, length int) (int, error) {
	u.mu.Lock()
	rawURL := u.linkURL
	hdr := u.linkHdr
	u.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+int64(length)-1))
	// P3：仅透传白名单请求头（天翼需 UA；响应语义头如 Content-Type 不得带进请求）
	if hdr != nil {
		for _, k := range []string{"User-Agent", "Referer"} {
			if v := hdr.Get(k); v != "" {
				req.Header.Set(k, v)
			}
		}
	}

	resp, err := u.httpc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("vault upstream: 请求失败: %v: %w", err, driver.ErrUpstream)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusPartialContent:
		// 严格校验 Content-Range（I10：不符 → 失效重试）：
		// 解析失败或边界非法（end < start、已知总长时 end >= total 等）不得作为可信完整性证据。
		cr := resp.Header.Get("Content-Range")
		crStart, crEnd, crTotal, ok := parseContentRange(cr)
		if !ok {
			return 0, fmt.Errorf("vault upstream: Content-Range 解析失败或边界非法 %q: %w", cr, driver.ErrUpstream)
		}
		if crStart != off {
			return 0, fmt.Errorf("vault upstream: Content-Range 与请求区间不符: %q: %w", cr, driver.ErrUpstream)
		}
		// 响应声明的区间不得超过本次请求区间（合法短窗口仅允许更短）：
		// crEnd-crStart+1 ≤ length ⇔ crEnd-crStart < length
		if crEnd-crStart >= int64(length) {
			return 0, fmt.Errorf("vault upstream: Content-Range 区间超出请求范围（请求长 %d）: %q: %w",
				length, cr, driver.ErrUpstream)
		}
		// A（RV-2026-11-18-01）：直接读入复用窗口缓冲，消除 io.ReadAll 中转的
		// old+new 双份瞬时峰值（约 7 MiB/流，真机 4 并发流曾致内存耗尽崩溃）。
		// 不变式：填充前先将 bufStart/bufEnd 置 0 使缓冲不可读；填充完成后持锁
		// 一次性发布两个偏移。网络读取期间不持 mu（避免阻塞信号量/Close 路径）。
		// U4a 串行契约下填充期间无其他 goroutine 访问本 Upstream，但不得依赖该
		// 前提绕过「先置无效再填充」步骤。
		u.mu.Lock()
		if cap(u.buf) < length+1 {
			u.buf = make([]byte, length+1) // 一次性预扩，避免 append 触发 growslice
		}
		u.bufStart, u.bufEnd = 0, 0
		data := u.buf[:length+1]
		u.mu.Unlock()

		n := 0
		zero := 0 // P1（RV-2026-11-18-02）：连续零字节读取计数（io.Copy 同款防死循环，阈值 100）
		for n < len(data) {
			m, err := resp.Body.Read(data[n:])
			n += m
			if err != nil {
				if err == io.EOF {
					break // 读至 EOF 或 length+1 上限（与旧 LimitReader 语义等价）
				}
				return 0, fmt.Errorf("vault upstream: 读取失败: %v: %w", err, driver.ErrUpstream) // P8
			}
			if m == 0 {
				zero++
				if zero >= 100 {
					return 0, fmt.Errorf("vault upstream: 连续 %d 次零字节读取（上游连接异常）: %w", zero, driver.ErrUpstream)
				}
			} else {
				zero = 0
			}
		}
		data = data[:n]
		// 响应体长度必须严格等于 Content-Range 声明的区间长度：少于 = 传输截断，
		// 多于 = 未经 Content-Range 覆盖的额外字节。两者都按上游传输错误处理
		// （不得计入成功数据响应、不得发布缓冲区）；是否换签名由 fetchRange 决定。
		if claim := crEnd - crStart + 1; int64(n) != claim {
			return 0, fmt.Errorf("vault upstream: 响应体长度与 Content-Range 不符（%d/%d）: %w", n, claim, driver.ErrUpstream)
		}
		// U2：无论顺序/随机都写入缓冲（随机读替换旧缓冲，后续顺序读自然延续）；
		// 同一次持锁中记录完整性状态（总长/强 ETag/响应计数）。
		u.mu.Lock()
		if err := u.recordDataResponseLocked(crTotal, resp.Header.Get("ETag")); err != nil {
			u.mu.Unlock()
			return 0, err
		}
		u.buf = data
		u.bufStart = off
		u.bufEnd = off + int64(n)
		u.mu.Unlock()
		c := copy(p, data)
		if c < len(p) {
			// P9：合法短窗口（CDN 返回比请求更短的区间且未到文件尾/总额未知）
			// → 返回 (c, nil) 由 ReadAt 循环续拉，不得误报 EOF
			if crTotal < 0 || crEnd+1 < crTotal {
				return c, nil
			}
			return c, io.EOF
		}
		return c, nil

	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		// I2：off 恰等于（或超过）文件长度时按 io.ReaderAt 语义返回 EOF
		// （服务端对 bytes=N- 且 N==size 返回 416，Content-Range: bytes */size）
		if total, ok := parseUnsatisfiedRange(resp.Header.Get("Content-Range")); ok && off >= total {
			u.mu.Lock()
			err := u.recordTotalLocked(total)
			u.mu.Unlock()
			if err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		return 0, errRangeInvalid

	case resp.StatusCode == http.StatusForbidden:
		return 0, fmt.Errorf("vault upstream: 签名过期（403）: %w", driver.ErrUpstream)

	case resp.StatusCode == http.StatusOK:
		return 0, errIgnoredRange

	default:
		return 0, fmt.Errorf("vault upstream: HTTP %d: %w", resp.StatusCode, driver.ErrUpstream)
	}
}

// discardServe 200 分级中的「丢弃到偏移」路径（I10）。
// 注（P5）：此路径读完即弃 body，放弃 keep-alive 连接复用（可接受取舍）。
func (u *Upstream) discardServe(ctx context.Context, p []byte, off int64) (int, error) {
	u.mu.Lock()
	rawURL := u.linkURL
	hdr := u.linkHdr
	u.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return 0, err
	}
	if hdr != nil {
		for _, k := range []string{"User-Agent", "Referer"} {
			if v := hdr.Get(k); v != "" {
				req.Header.Set(k, v)
			}
		}
	}
	resp, err := u.httpc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("vault upstream: 丢弃请求失败: %v: %w", err, driver.ErrUpstream)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("vault upstream: 丢弃请求状态 %d: %w", resp.StatusCode, driver.ErrUpstream)
	}
	// 200 忽略 Range 兜底路径：无可信总长度/版本信息，认证前失败不得判为清单损坏
	u.mu.Lock()
	u.unreliable = true
	u.mu.Unlock()
	if _, err := io.CopyN(io.Discard, resp.Body, off); err != nil {
		return 0, fmt.Errorf("vault upstream: 丢弃失败: %v: %w", err, driver.ErrUpstream)
	}
	n, err := io.ReadFull(resp.Body, p)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return 0, fmt.Errorf("vault upstream: 读取失败: %w", err)
	}
	return n, nil
}

// Close 关闭上游（丢弃缓冲）
func (u *Upstream) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	u.buf = nil
	u.bufStart, u.bufEnd = 0, 0
	return nil
}

var _ RangeSource = (*Upstream)(nil)
