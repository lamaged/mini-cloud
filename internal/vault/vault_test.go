package vault

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"math/rand"
	"net/http/httptest"
	"os"
	"path"
	"sort"
	"strings"
	"testing"
	"time"

	"mini-cloud/internal/driver"
	"mini-cloud/internal/model"
)

// fakeRaw 内存假云盘：模拟 local 驱动（Link 返回 seekable 数据流）
type fakeRaw struct {
	files         map[string][]byte // 挂载内路径 → 内容
	urlOnly       bool              // 模拟天翼/移动：Link 只返回 URL（302 模式）
	urlOnlyURL    string            // urlOnly 时返回的 URL（默认不可达域名；测试可指向拒绝端口加速）
	streamOnly    bool              // 模拟百度：Reader 不可 seek（P14）
	statReader    bool              // Link 返回带 Stat() 能力的 Reader（P3 测试）
	statSizeDelta int64             // statReader 时 Stat().Size() 报告值 = 实际长度 + delta
}

// onlyReader 只有 Read 没有 ReadAt（模拟百度代理流）
type onlyReader struct{ r io.Reader }

func (o *onlyReader) Read(p []byte) (int, error) { return o.r.Read(p) }

// fakeRaw 字段补充（P14）

func (f *fakeRaw) Name() string                   { return "local" }
func (f *fakeRaw) Init(ctx context.Context) error { return nil }
func (f *fakeRaw) List(ctx context.Context, p string) ([]model.Obj, error) {
	p = path.Clean("/" + p)
	prefix := p
	if prefix != "/" {
		prefix += "/"
	}
	var objs []model.Obj
	seen := map[string]bool{}
	for k := range f.files {
		if path.Dir("/"+k) == p {
			name := path.Base(k)
			if !seen[name] {
				objs = append(objs, model.Obj{Name: name, Size: int64(len(f.files[k])), IsDir: false})
				seen[name] = true
			}
		}
	}
	_ = prefix
	// 目录：从文件路径推断（含显式目录条目）
	dirSeen := map[string]bool{}
	for k := range f.files {
		d := path.Dir("/" + k)
		for ; d != "/" && !dirSeen[d]; d = path.Dir(d) {
			dirSeen[d] = true
		}
	}
	for d := range dirSeen {
		if path.Dir(d) == p {
			objs = append(objs, model.Obj{Name: path.Base(d), IsDir: true})
		}
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].Name < objs[j].Name })
	return objs, nil
}
func (f *fakeRaw) Link(ctx context.Context, p string) (*model.Link, error) {
	// 与真实驱动一致：路径为挂载内相对形式（无前导斜杠）
	p = path.Clean("/" + p)
	p = p[1:]
	data, ok := f.files[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	if f.urlOnly {
		base := f.urlOnlyURL
		if base == "" {
			base = "https://cdn.example.com"
		}
		return &model.Link{URL: base + "/" + p}, nil // 302 模式：无数据流
	}
	if f.streamOnly {
		// 百度代理流：只有 Read 无 ReadAt（P14）
		return &model.Link{Reader: io.NopCloser(&onlyReader{r: bytes.NewReader(data)})}, nil
	}
	if f.statReader {
		return &model.Link{Reader: &statMemReader{
			Reader: bytes.NewReader(data),
			size:   int64(len(data)) + f.statSizeDelta,
		}}, nil
	}
	return &model.Link{Reader: &memReader{Reader: bytes.NewReader(data)}}, nil
}

type memReader struct {
	*bytes.Reader
}

func (m *memReader) Close() error { return nil }

// statMemReader 带 Stat() 能力接口的 Reader（模拟本地 *os.File，P3）
type statMemReader struct {
	*bytes.Reader
	size int64
}

func (m *statMemReader) Close() error { return nil }
func (m *statMemReader) Stat() (os.FileInfo, error) {
	return &plainFileInfo{name: "stat", size: m.size}, nil
}

// buildTestVault 构造一个带 vault 根（backup）的假云盘 + 明文样本
func buildTestVault(t *testing.T, withManifest bool) (*fakeRaw, []byte, []byte) {
	t.Helper()
	master := bytes.Repeat([]byte{0x5A}, 32)
	plain := []byte("你好，加密视频内容 hello vault!")
	fileID := [16]byte{7, 7, 7, 7}
	objID := EncodeFileID(fileID)

	meta := &Metadata{V: 1, P: "/电影/a.mkv", N: "a.mkv", S: int64(len(plain)),
		M: 1712345678, T: "video/x-matroska"}
	var objBuf bytes.Buffer
	h, shaHex, err := EncryptObject(&objBuf, master, bytes.NewReader(plain), int64(len(plain)), fileID, meta)
	if err != nil {
		t.Fatalf("EncryptObject: %v", err)
	}

	f := &fakeRaw{files: map[string][]byte{
		"backup/dir1/" + ObjectPath(objID): objBuf.Bytes(),
		"普通视频.mkv":                         []byte("normal-video-data"),
	}}

	if withManifest {
		m := &Manifest{V: 1,
			Files: []Entry{{
				Path: "/电影/a.mkv", Name: "a.mkv", Size: int64(len(plain)), MTime: 1712345678,
				MIME: "video/x-matroska", FileID: objID, Obj: ObjectPath(objID),
				HeaderSHA256: hex.EncodeToString(h.HeaderHash()), SHA256: shaHex,
			}},
			Dirs: []string{"/电影"},
		}
		var mf bytes.Buffer
		if err := SaveManifest(&mf, ManifestKey(master), m); err != nil {
			t.Fatalf("SaveManifest: %v", err)
		}
		f.files["backup/dir1/_mc/manifest.mcf"] = mf.Bytes()
	}
	return f, master, plain
}

func newTestVault(t *testing.T, f *fakeRaw, master []byte, maxStreams int) *Vault {
	t.Helper()
	// R2-1：上限为进程级共享——测试按需设置并恢复（默认 3）
	SetGlobalStreamLimit(maxStreams)
	t.Cleanup(func() { SetGlobalStreamLimit(3) })
	v := New(f, f, master, Config{Paths: []string{"backup"}, MaxStreams: maxStreams})
	if err := v.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return v
}

func TestVaultListVirtual(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	// 容器本身：物理列表（子目录 dir1 可见）
	objs, err := v.List(context.Background(), "/backup")
	if err != nil {
		t.Fatalf("List /backup: %v", err)
	}
	if len(objs) != 1 || objs[0].Name != "dir1" || !objs[0].IsDir {
		t.Errorf("容器物理列表不符: %+v", objs)
	}
	// 子根：虚拟树 = 原始文件名，绝不出现 _mc
	objs1, err := v.List(context.Background(), "/backup/dir1")
	if err != nil {
		t.Fatalf("List /backup/dir1: %v", err)
	}
	if len(objs1) != 1 || objs1[0].Name != "电影" || !objs1[0].IsDir {
		t.Errorf("子根虚拟列表不符: %+v", objs1)
	}
	objs2, err := v.List(context.Background(), "/backup/dir1/电影")
	if err != nil {
		t.Fatalf("List /backup/电影: %v", err)
	}
	if len(objs2) != 1 || objs2[0].Name != "a.mkv" || objs2[0].IsDir {
		t.Errorf("虚拟文件列表不符: %+v", objs2)
	}
	// D3：ETag 与 ContentType 唯一来源
	if objs2[0].ETag == "" || objs2[0].ContentType != "video/x-matroska" {
		t.Errorf("ETag/ContentType 未填充: %+v", objs2[0])
	}
	// 子根 _mc 屏蔽：PROPFIND/List 403
	if _, err := v.List(context.Background(), "/backup/dir1/_mc"); !errors.Is(err, driver.ErrForbidden) {
		t.Errorf("子根 _mc List 应 403，got %v", err)
	}
	// 容器级保留名（旧结构 _mc）：非单元 → 未找到（统一口径；扫描告警提示迁移）
	if _, err := v.List(context.Background(), "/backup/_mc"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("保留名 _mc List 应未找到，got %v", err)
	}
}

func TestVaultLinkPlaintextAndForbidden(t *testing.T) {
	f, master, plain := buildTestVault(t, true)
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	// 虚拟文件 → 明文
	link, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	got, err := io.ReadAll(link.Reader)
	link.Reader.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Error("解密内容与明文不符")
	}
	if link.Header.Get("Content-Type") != "video/x-matroska" {
		t.Errorf("Content-Type = %q", link.Header.Get("Content-Type"))
	}

	// _mc 密文对象：403，绝不返回密文
	if _, err := v.Link(context.Background(), "/backup/dir1/_mc/manifest.mcf"); !errors.Is(err, driver.ErrForbidden) {
		t.Errorf("_mc Link 应 403，got %v", err)
	}
	if _, err := v.Link(context.Background(), "/backup/dir1/_mc/o/x.bin"); !errors.Is(err, driver.ErrForbidden) {
		t.Errorf("对象 Link 应 403，got %v", err)
	}
	// 虚拟树中不存在的路径：not found
	if _, err := v.Link(context.Background(), "/backup/dir1/不存在.mkv"); err == nil {
		t.Error("虚拟树外路径应 not found")
	}
}

func TestVaultNonVaultDelegates(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	// 非 vault 路径：原样委托（302 行为不变）
	link, err := v.Link(context.Background(), "/普通视频.mkv")
	if err != nil {
		t.Fatalf("Link 普通: %v", err)
	}
	got, _ := io.ReadAll(link.Reader)
	link.Reader.Close()
	if string(got) != "normal-video-data" {
		t.Error("非 vault 路径未正确委托")
	}
}

func TestVaultMissingManifestEmptyDir(t *testing.T) {
	f, master, _ := buildTestVault(t, false) // backup 目录存在但无 manifest
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	objs, err := v.List(context.Background(), "/backup/dir1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objs) != 0 {
		t.Errorf("manifest 缺失应显示空目录: %+v", objs)
	}
	// 含 _mc 的目录必须保有 vault 语义：_mc 恒 403
	if _, err := v.List(context.Background(), "/backup/dir1/_mc"); !errors.Is(err, driver.ErrForbidden) {
		t.Errorf("manifest 缺失时 _mc 仍应 403，got %v", err)
	}
	if v.Warning() == "" {
		t.Error("manifest 缺失应有健康提示")
	}
}

// TestVaultURLOnlyDriverUnreadableManifest I1 演进（Phase 1 语义）：URL 型驱动已支持
// （manifest 经取数层读取）；但取数失败（如假域名不可达）时——空目录 + 告警，不崩溃
func TestVaultURLOnlyDriverUnreadableManifest(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	f.urlOnly = true
	f.urlOnlyURL = "http://127.0.0.1:1" // 本地拒绝端口：连接立即失败，加速测试
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	objs, err := v.List(context.Background(), "/backup/dir1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objs) != 0 {
		t.Errorf("manifest 不可读应显示空目录: %+v", objs)
	}
	// 首次扫描（无旧树）读取失败：告警必须是「读取失败，暂时显示为空」，不是「校验失败」
	if w := v.Warning(); !strings.Contains(w, "加密清单读取失败") || !strings.Contains(w, "暂时显示为空") {
		t.Errorf("manifest 不可读告警不符: %q", w)
	}
	// 空树仍保 vault 语义：_mc 恒 403
	if _, err := v.List(context.Background(), "/backup/dir1/_mc"); !errors.Is(err, driver.ErrForbidden) {
		t.Errorf("manifest 不可读时 _mc 仍应 403，got %v", err)
	}
}

// buildURLVault 构造 URL 型驱动的完整 vault（httptest CDN 同时服务 manifest 与对象）
func buildURLVault(t *testing.T, maxStreams int) (*Vault, *fakeURLDriver, *rangeCDN, []byte, string) {
	t.Helper()
	SetGlobalStreamLimit(maxStreams) // R2-1：全局共享上限
	t.Cleanup(func() { SetGlobalStreamLimit(3) })
	master := bytes.Repeat([]byte{0x6B}, 32)
	plain := []byte("Phase1 云盘播放端到端内容 hello tianyi!")
	fileID := [16]byte{3, 3, 3, 3}
	objID := EncodeFileID(fileID)

	meta := &Metadata{V: 1, P: "/电影/a.mkv", N: "a.mkv", S: int64(len(plain)), M: 1712345678, T: "video/x-matroska"}
	var objBuf bytes.Buffer
	h, shaHex, err := EncryptObject(&objBuf, master, bytes.NewReader(plain), int64(len(plain)), fileID, meta)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{V: 1, Files: []Entry{{
		Path: "/电影/a.mkv", Name: "a.mkv", Size: int64(len(plain)), MTime: 1712345678,
		MIME: "video/x-matroska", FileID: objID, Obj: ObjectPath(objID),
		HeaderSHA256: hex.EncodeToString(h.HeaderHash()), SHA256: shaHex,
	}}, Dirs: []string{"/电影"}}
	var mf bytes.Buffer
	if err := SaveManifest(&mf, ManifestKey(master), m); err != nil {
		t.Fatal(err)
	}

	objKey := "backup/dir1/" + ObjectPath(objID)
	cdn := &rangeCDN{byPath: map[string][]byte{
		"/backup/dir1/_mc/manifest.mcf": mf.Bytes(),
		"/" + objKey:                    objBuf.Bytes(),
	}}
	ts := httptest.NewServer(cdn)
	t.Cleanup(ts.Close)
	drv := &fakeURLDriver{baseURL: ts.URL}
	drv.files = map[string][]byte{"backup/dir1/_mc/manifest.mcf": mf.Bytes(), objKey: objBuf.Bytes()}
	v := New(drv, drv, master, Config{Paths: []string{"backup"}, MaxStreams: maxStreams})
	if err := v.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return v, drv, cdn, plain, objID
}

// TestVaultLinkViaUpstream Phase 1 核心集成：URL 型驱动全链路
// （manifest 经取数层 → 虚拟列表 → 解密数据流经云盘 Range）
func TestVaultLinkViaUpstream(t *testing.T) {
	v, _, _, plain, _ := buildURLVault(t, 4)
	defer v.Stop()

	objs, err := v.List(context.Background(), "/backup/dir1/电影")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objs) != 1 || objs[0].Name != "a.mkv" {
		t.Fatalf("虚拟列表不符: %+v", objs)
	}
	link, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	got, err := io.ReadAll(link.Reader)
	link.Reader.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("云盘取数解密内容与明文不符")
	}
}

// TestVaultSemaphoreBeforeLink U3：信号量在 raw.Link（云盘 API）之前获取——
// 超限拒绝时不得多调用一次 Link
func TestVaultSemaphoreBeforeLink(t *testing.T) {
	v, drv, _, _, _ := buildURLVault(t, 1)
	defer v.Stop()

	old := acquireTimeout
	acquireTimeout = 100 * time.Millisecond
	defer func() { acquireTimeout = old }()

	link1, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("Link 1: %v", err)
	}
	baseline := drv.linkCalls.Load()
	if _, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv"); !errors.Is(err, driver.ErrTooManyStreams) {
		link1.Reader.Close()
		t.Fatalf("第二路应被信号量拒绝，got %v", err)
	}
	if drv.linkCalls.Load() != baseline {
		t.Errorf("信号量拒绝后不应再调用云盘 Link：before=%d after=%d", baseline, drv.linkCalls.Load())
	}
	link1.Reader.Close()
}

// TestVaultBindingMismatch I3：对象内嵌 metadata.p 与请求路径不一致 → 拒绝（防跨对象替换）
func TestVaultBindingMismatch(t *testing.T) {
	master := bytes.Repeat([]byte{0x6B}, 32)
	plain := []byte("stolen content")
	fileID := [16]byte{4, 4, 4, 4}
	objID := EncodeFileID(fileID)

	// 对象内嵌路径是 /别的目录/b.mkv，但 manifest 把它挂到 /电影/a.mkv
	meta := &Metadata{V: 1, P: "/别的目录/b.mkv", N: "b.mkv", S: int64(len(plain)), M: 1}
	var objBuf bytes.Buffer
	h, shaHex, err := EncryptObject(&objBuf, master, bytes.NewReader(plain), int64(len(plain)), fileID, meta)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{V: 1, Files: []Entry{{
		Path: "/电影/a.mkv", Name: "a.mkv", Size: int64(len(plain)), MTime: 1,
		MIME: "video/x-matroska", FileID: objID, Obj: ObjectPath(objID),
		HeaderSHA256: hex.EncodeToString(h.HeaderHash()), SHA256: shaHex,
	}}}
	var mf bytes.Buffer
	if err := SaveManifest(&mf, ManifestKey(master), m); err != nil {
		t.Fatal(err)
	}
	objKey := "backup/dir1/" + ObjectPath(objID)
	cdn := &rangeCDN{byPath: map[string][]byte{
		"/backup/dir1/_mc/manifest.mcf": mf.Bytes(),
		"/" + objKey:                    objBuf.Bytes(),
	}}
	ts := httptest.NewServer(cdn)
	t.Cleanup(ts.Close)
	drv := &fakeURLDriver{baseURL: ts.URL}
	drv.files = map[string][]byte{"backup/dir1/_mc/manifest.mcf": mf.Bytes(), objKey: objBuf.Bytes()}
	v := New(drv, drv, master, Config{Paths: []string{"backup"}})
	if err := v.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer v.Stop()

	if _, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv"); err == nil ||
		!strings.Contains(err.Error(), "绑定校验失败") {
		t.Errorf("路径绑定不一致必须被拒绝，got %v", err)
	}
}

// TestVaultETagSameSource I3：GET 响应 ETag 与 PROPFIND 列表同源
func TestVaultETagSameSource(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	objs, err := v.List(context.Background(), "/backup/dir1/电影")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	link, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	link.Reader.Close()
	if objs[0].ETag == "" || link.Header.Get("ETag") != objs[0].ETag {
		t.Errorf("ETag 不同源: PROPFIND=%q GET=%q", objs[0].ETag, link.Header.Get("ETag"))
	}
}

// TestVaultLinkEmptyMIME I5：manifest 条目 MIME 为空（无扩展名/未知类型文件）时
// Link 不得 panic、响应不设 Content-Type、ETag 照常
func TestVaultLinkEmptyMIME(t *testing.T) {
	master := bytes.Repeat([]byte{0x5A}, 32)
	plain := []byte("no-extension file")
	fileID := [16]byte{9, 9, 9, 9}
	objID := EncodeFileID(fileID)

	meta := &Metadata{V: 1, P: "/资料/无扩展名", N: "无扩展名", S: int64(len(plain))}
	var objBuf bytes.Buffer
	h, shaHex, err := EncryptObject(&objBuf, master, bytes.NewReader(plain), int64(len(plain)), fileID, meta)
	if err != nil {
		t.Fatalf("EncryptObject: %v", err)
	}
	m := &Manifest{V: 1, Files: []Entry{{
		Path: "/资料/无扩展名", Name: "无扩展名", Size: int64(len(plain)), MTime: 1,
		MIME: "", FileID: objID, Obj: ObjectPath(objID),
		HeaderSHA256: hex.EncodeToString(h.HeaderHash()), SHA256: shaHex,
	}}}
	var mf bytes.Buffer
	if err := SaveManifest(&mf, ManifestKey(master), m); err != nil {
		t.Fatal(err)
	}
	f := &fakeRaw{files: map[string][]byte{
		"backup/dir1/" + ObjectPath(objID): objBuf.Bytes(),
		"backup/dir1/_mc/manifest.mcf":     mf.Bytes(),
	}}
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	link, err := v.Link(context.Background(), "/backup/dir1/资料/无扩展名")
	if err != nil {
		t.Fatalf("Link（空 MIME）: %v", err)
	}
	got, err := io.ReadAll(link.Reader)
	link.Reader.Close()
	if err != nil || !bytes.Equal(got, plain) {
		t.Errorf("明文不符: %v", err)
	}
	if ct := link.Header.Get("Content-Type"); ct != "" {
		t.Errorf("空 MIME 不应设置 Content-Type，got %q", ct)
	}
	if et := link.Header.Get("ETag"); et == "" {
		t.Error("ETag 必须照常设置")
	}
}

// TestVaultStreamLimitDoubleClose P16：重复 Close 幂等（信号量只释放一次）
func TestVaultStreamLimitDoubleClose(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	SetGlobalStreamLimit(1) // R2-1：全局共享上限
	t.Cleanup(func() { SetGlobalStreamLimit(3) })
	v := New(f, f, master, Config{Paths: []string{"backup"}, MaxStreams: 1})
	if err := v.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer v.Stop()

	old := acquireTimeout
	acquireTimeout = 100 * time.Millisecond
	defer func() { acquireTimeout = old }()

	link1, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("Link 1: %v", err)
	}
	link1.Reader.Close()
	link1.Reader.Close() // 重复关闭：不得重复释放导致信号量超发
	v.sem.mu.Lock()
	if v.sem.avail > v.sem.max {
		t.Errorf("双 Close 重复释放：avail=%d > max=%d", v.sem.avail, v.sem.max)
	}
	v.sem.mu.Unlock()
}

func TestVaultStreamLimit(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	SetGlobalStreamLimit(1) // R2-1：全局共享上限
	t.Cleanup(func() { SetGlobalStreamLimit(3) })
	v := New(f, f, master, Config{Paths: []string{"backup"}, MaxStreams: 1})
	if err := v.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer v.Stop()

	old := acquireTimeout
	acquireTimeout = 100 * time.Millisecond
	defer func() { acquireTimeout = old }()

	link1, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("Link 1: %v", err)
	}
	// 第 2 路超上限：必须被拒绝（不排队）
	if _, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv"); err == nil {
		link1.Reader.Close()
		t.Fatal("max_streams=1 时第二路应被拒绝")
	}
	// 关闭第一路后重试应成功
	link1.Reader.Close()
	link2, err2 := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err2 != nil {
		t.Fatalf("关闭后 Link 2: %v", err2)
	}
	link2.Reader.Close()
}

// TestVaultStreamOnlyDriverSkipped P14：不可 seek 的流式驱动（百度）完全不建 vault 根——
// 物理视图原样委托、无告警
func TestVaultStreamOnlyDriverSkipped(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	f.streamOnly = true
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	// 流式驱动禁用整挂载 Vault：全部路径物理视图（dir1 及其中 _mc 可见）
	objs, err := v.List(context.Background(), "/backup")
	if err != nil {
		t.Fatalf("List /backup: %v", err)
	}
	if len(objs) != 1 || objs[0].Name != "dir1" {
		t.Errorf("流式驱动应保持物理视图，实际: %+v", objs)
	}
	objs2, err := v.List(context.Background(), "/backup/dir1")
	if err != nil {
		t.Fatalf("List /backup/dir1: %v", err)
	}
	found := false
	for _, o := range objs2 {
		if o.Name == "_mc" && o.IsDir {
			found = true
		}
	}
	if !found {
		t.Errorf("流式驱动物理视图应含 _mc，实际: %+v", objs2)
	}
	if v.Warning() != "" {
		t.Errorf("跳过的驱动不应产生告警，got %q", v.Warning())
	}
}

// ============ Phase 2（§5.1 容器方案） ============

// forceDue 把容器扫描时间拨回，使下次 List 触发懒扫描（测试用）
func forceDue(v *Vault, cont string) {
	v.mu.Lock()
	if c := v.containers[cont]; c != nil {
		c.lastScan = time.Time{}
	}
	v.mu.Unlock()
}

// TestContainerScanAutoDiscover 新增子目录 → 同步扫描后自动挂成加密单元
func TestContainerScanAutoDiscover(t *testing.T) {
	f, master, _ := buildTestVault(t, true) // backup/dir1
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	// 新增 dir2：加密对象 + manifest（内容用同一明文重建）
	plain2 := []byte("第二个加密单元")
	fileID2 := [16]byte{8, 8, 8, 8}
	objID2 := EncodeFileID(fileID2)
	meta2 := &Metadata{V: 1, P: "/剧集/b.mkv", N: "b.mkv", S: int64(len(plain2)), M: 1}
	var buf2 bytes.Buffer
	h2, sha2, err := EncryptObject(&buf2, master, bytes.NewReader(plain2), int64(len(plain2)), fileID2, meta2)
	if err != nil {
		t.Fatal(err)
	}
	m2 := &Manifest{V: 1, Files: []Entry{{
		Path: "/剧集/b.mkv", Name: "b.mkv", Size: int64(len(plain2)), MTime: 1,
		FileID: objID2, Obj: ObjectPath(objID2),
		HeaderSHA256: hex.EncodeToString(h2.HeaderHash()), SHA256: sha2,
	}}}
	var mf2 bytes.Buffer
	if err := SaveManifest(&mf2, ManifestKey(master), m2); err != nil {
		t.Fatal(err)
	}
	f.files["backup/dir2/"+ObjectPath(objID2)] = buf2.Bytes()
	f.files["backup/dir2/_mc/manifest.mcf"] = mf2.Bytes()

	// 扫描前：dir2 非加密单元 → 「未找到」（PM 口径：不认识即不管）
	if _, err := v.List(context.Background(), "/backup/dir2"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("扫描前非单元路径应未找到，got %v", err)
	}
	// 同步扫描（模拟 TTL 到期后的后台扫描）
	v.scan(context.Background(), "backup", false)

	objs, err := v.List(context.Background(), "/backup/dir2")
	if err != nil {
		t.Fatalf("List dir2: %v", err)
	}
	if len(objs) != 1 || objs[0].Name != "剧集" {
		t.Errorf("dir2 虚拟树未生效: %+v", objs)
	}
	link, err := v.Link(context.Background(), "/backup/dir2/剧集/b.mkv")
	if err != nil {
		t.Fatalf("Link b.mkv: %v", err)
	}
	got, _ := io.ReadAll(link.Reader)
	link.Reader.Close()
	if !bytes.Equal(got, plain2) {
		t.Error("dir2 解密内容不符")
	}
}

// TestContainerRefreshNoChange I4：清单未变化 → 树指针不变（零成本跳过）
func TestContainerRefreshNoChange(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	v.mu.RLock()
	before := v.containers["backup"].roots["dir1"]
	v.mu.RUnlock()
	v.scan(context.Background(), "backup", false)
	v.mu.RLock()
	after := v.containers["backup"].roots["dir1"]
	v.mu.RUnlock()
	if before != after {
		t.Error("清单未变化时不得重建树（摘要比对失效）")
	}
}

// TestContainerRefreshRebuild 清单变化 → 原子重建（新文件可见、旧链接缓存清空）
func TestContainerRefreshRebuild(t *testing.T) {
	f, master, plain := buildTestVault(t, true)
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	// 新清单：加第二个文件
	fileID2 := [16]byte{6, 6, 6, 6}
	objID2 := EncodeFileID(fileID2)
	plain2 := []byte("第二个文件内容")
	meta2 := &Metadata{V: 1, P: "/电影/b.mkv", N: "b.mkv", S: int64(len(plain2)), M: 1}
	var buf2 bytes.Buffer
	h2, sha2, err := EncryptObject(&buf2, master, bytes.NewReader(plain2), int64(len(plain2)), fileID2, meta2)
	if err != nil {
		t.Fatal(err)
	}
	// 复用原清单里的旧条目（不得重加密——随机 nonce 会使 header 哈希改变，I2 校验会失败）
	oldM, _, _, err := LoadManifestSum(bytes.NewReader(f.files["backup/dir1/_mc/manifest.mcf"]), ManifestKey(master))
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{V: 1, Files: append(append([]Entry{}, oldM.Files...), Entry{
		Path: "/电影/b.mkv", Name: "b.mkv", Size: int64(len(plain2)), MTime: 1,
		FileID: objID2, Obj: ObjectPath(objID2),
		HeaderSHA256: hex.EncodeToString(h2.HeaderHash()), SHA256: sha2,
	}), Dirs: []string{"/电影"}}
	var mf bytes.Buffer
	if err := SaveManifest(&mf, ManifestKey(master), m); err != nil {
		t.Fatal(err)
	}
	f.files["backup/dir1/"+ObjectPath(objID2)] = buf2.Bytes()
	f.files["backup/dir1/_mc/manifest.mcf"] = mf.Bytes()

	v.scan(context.Background(), "backup", false)
	objs, err := v.List(context.Background(), "/backup/dir1/电影")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objs) != 2 {
		t.Fatalf("重建后应含 2 个文件: %+v", objs)
	}
	// 旧对象仍可播放（fileID 不变）
	link, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("Link a.mkv: %v", err)
	}
	got, _ := io.ReadAll(link.Reader)
	link.Reader.Close()
	if !bytes.Equal(got, plain) {
		t.Error("旧对象播放内容不符")
	}
}

// TestContainerRemoveRoot 云端删除子目录 → 摘除子根、回落普通模式
func TestContainerRemoveRoot(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	delete(f.files, "backup/dir1/_mc/manifest.mcf")
	delete(f.files, "backup/dir1/"+ObjectPath(EncodeFileID([16]byte{7, 7, 7, 7})))
	v.scan(context.Background(), "backup", false)

	v.mu.RLock()
	_, exists := v.containers["backup"].roots["dir1"]
	v.mu.RUnlock()
	if exists {
		t.Error("云端消失的子目录应被摘除")
	}
	// 摘除后：非单元路径「未找到」（PM 口径）
	if _, err := v.List(context.Background(), "/backup/dir1"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("摘除后应未找到，got %v", err)
	}
	// 容器列表仅含加密单元：dir1 不再出现
	objs, err := v.List(context.Background(), "/backup")
	if err != nil {
		t.Fatalf("容器列表: %v", err)
	}
	for _, o := range objs {
		if o.Name == "dir1" {
			t.Error("摘除后容器列表不应再含 dir1")
		}
	}
}

// TestContainerReservedName 旧结构 backup/_mc → 屏蔽 403 + 告警
func TestContainerReservedName(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	f.files["backup/_mc/manifest.mcf"] = []byte("old-structure")
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	if _, err := v.List(context.Background(), "/backup/_mc"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("保留名目录应未找到，got %v", err)
	}
	if _, err := v.Link(context.Background(), "/backup/_mc/manifest.mcf"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("保留名文件 Link 应未找到，got %v", err)
	}
	if !strings.Contains(v.Warning(), "旧版加密文件夹") {
		t.Errorf("应告警提示迁移，got %q", v.Warning())
	}
}

// TestContainerNestedMcWarning P7：第三层 _mc 不被识别 → 检测告警
func TestContainerNestedMcWarning(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	f.files["backup/dir2/子/_mc/manifest.mcf"] = []byte("nested")
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	if !strings.Contains(v.Warning(), "更深层 _mc") {
		t.Errorf("第三层 _mc 应触发告警，got %q", v.Warning())
	}
	// dir2 不是 vault 单元：「未找到」——不认识即不管（密文同样拿不到）
	if _, err := v.List(context.Background(), "/backup/dir2/子"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("非单元路径应未找到，got %v", err)
	}
	if _, err := v.Link(context.Background(), "/backup/dir2/子/_mc/manifest.mcf"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("深层 _mc 的 Link 应未找到，got %v", err)
	}
}

// TestContainerLazyScanTrigger 懒刷新触发：TTL 到期后的 List 异步重建（轮询等待）
func TestContainerLazyScanTrigger(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	v := newTestVault(t, f, master, 4)
	defer v.Stop()

	// 新增 dir2（同一明文快速构建）
	fileID2 := [16]byte{8, 8, 8, 8}
	objID2 := EncodeFileID(fileID2)
	meta2 := &Metadata{V: 1, P: "/剧集/b.mkv", N: "b.mkv", S: 10, M: 1}
	var buf2 bytes.Buffer
	h2, sha2, err := EncryptObject(&buf2, master, bytes.NewReader([]byte("0123456789")), 10, fileID2, meta2)
	if err != nil {
		t.Fatal(err)
	}
	m2 := &Manifest{V: 1, Files: []Entry{{
		Path: "/剧集/b.mkv", Name: "b.mkv", Size: 10, MTime: 1,
		FileID: objID2, Obj: ObjectPath(objID2),
		HeaderSHA256: hex.EncodeToString(h2.HeaderHash()), SHA256: sha2,
	}}}
	var mf2 bytes.Buffer
	if err := SaveManifest(&mf2, ManifestKey(master), m2); err != nil {
		t.Fatal(err)
	}
	f.files["backup/dir2/"+ObjectPath(objID2)] = buf2.Bytes()
	f.files["backup/dir2/_mc/manifest.mcf"] = mf2.Bytes()

	forceDue(v, "backup")
	// 触发 List 立即返回（旧树），后台扫描异步生效
	objs, err := v.List(context.Background(), "/backup")
	if err != nil || len(objs) == 0 {
		t.Fatalf("触发 List 应正常返回: %v %+v", err, objs)
	}
	// 轮询等待异步扫描完成（≤2s）
	deadline := time.Now().Add(2 * time.Second)
	for {
		v.mu.RLock()
		_, ok := v.containers["backup"].roots["dir2"]
		v.mu.RUnlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("懒扫描未在 2s 内生效")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := v.List(context.Background(), "/backup/dir2/剧集"); err != nil {
		t.Errorf("懒扫描后 dir2 虚拟树应可用: %v", err)
	}
}

// TestContainerWarningClears 告警为本轮状态：问题修复后下轮扫描自动清除（真机发现）
func TestContainerWarningClears(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	f.files["backup/dir2/子/_mc/manifest.mcf"] = []byte("nested")
	v := newTestVault(t, f, master, 4)
	defer v.Stop()
	if !strings.Contains(v.Warning(), "更深层 _mc") {
		t.Fatalf("应检测到深层 _mc 告警，got %q", v.Warning())
	}
	// 修复：删掉深层 _mc，dir2 改为正规单元（复用 dir1 的 manifest 与对象）
	objID1 := EncodeFileID([16]byte{7, 7, 7, 7})
	delete(f.files, "backup/dir2/子/_mc/manifest.mcf")
	f.files["backup/dir2/_mc/manifest.mcf"] = f.files["backup/dir1/_mc/manifest.mcf"]
	f.files["backup/dir2/"+ObjectPath(objID1)] = f.files["backup/dir1/"+ObjectPath(objID1)]
	v.scan(context.Background(), "backup", false)
	if w := v.Warning(); strings.Contains(w, "更深层 _mc") {
		t.Errorf("问题修复后告警应清除，got %q", w)
	}
	// dir2 成为加密单元
	if _, err := v.List(context.Background(), "/backup/dir2"); err != nil {
		t.Errorf("dir2 应成为加密单元: %v", err)
	}
}

// TestGlobalStreamSemShared R2-1：并发额度进程级共享——A 挂载占用后 B 挂载同被限制
func TestGlobalStreamSemShared(t *testing.T) {
	SetGlobalStreamLimit(1)
	t.Cleanup(func() { SetGlobalStreamLimit(3) })
	f, master, _ := buildTestVault(t, true)
	va := New(f, f, master, Config{Paths: []string{"backup"}})
	if err := va.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer va.Stop()
	vb := New(f, f, master, Config{Paths: []string{"backup"}})
	if err := vb.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer vb.Stop()

	old := acquireTimeout
	acquireTimeout = 100 * time.Millisecond
	defer func() { acquireTimeout = old }()

	linkA, err := va.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("A 挂载 Link: %v", err)
	}
	// B 挂载（不同 Vault 实例）应受同一全局额度限制
	if _, err := vb.Link(context.Background(), "/backup/dir1/电影/a.mkv"); err == nil {
		linkA.Reader.Close()
		t.Fatal("全局额度下 B 挂载应被拒绝")
	}
	linkA.Reader.Close()
	// 释放后 B 可获取
	linkB, err := vb.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("释放后 B Link: %v", err)
	}
	linkB.Reader.Close()
}

// TestManifestSemCrossInstanceContention ③：两个 Vault 实例（模拟两个挂载）共享同一
// manifest 解析额度——额度占满后另一实例的扫描阻塞，释放后恢复。
// 注：占额度用「手工填 token」这一确定性手段（等价于另一实例正在解析中；
// fakeRaw 解析瞬时完成，无法靠真实解析自然占住额度）。
func TestManifestSemCrossInstanceContention(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	va := New(f, f, master, Config{Paths: []string{"backup"}})
	if err := va.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer va.Stop()
	vb := New(f, f, master, Config{Paths: []string{"backup"}})
	if err := vb.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer vb.Stop()

	old := manifestReadTimeout
	manifestReadTimeout = 2 * time.Second // 缩短预算，防测试慢与超时边界抖动
	defer func() { manifestReadTimeout = old }()

	// 占满全局额度（2 槽）
	globalManifestSem <- struct{}{}
	globalManifestSem <- struct{}{}

	done := make(chan struct{})
	go func() {
		vb.scan(context.Background(), "backup", false) // vb（另一实例）在额度上阻塞
		close(done)
	}()
	// 100ms 内不得完成（正在等待额度）
	select {
	case <-done:
		t.Fatal("额度占满时扫描不应完成")
	case <-time.After(100 * time.Millisecond):
	}
	// 释放一个槽 → 扫描应完成
	<-globalManifestSem
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("释放额度后扫描应在 2s 内完成")
	}
	<-globalManifestSem // 释放另一槽
}

// TestManifestSemBudgetTimeout ④：等待额度期间按 manifestReadTimeout 预算退出，不傻等。
// 注（P9）：懒扫描用后台 ctx，调用方取消不传导（设计如此）——额度等待的退出
// 依据是每目录 5s 预算，而非父 ctx 取消；测试缩短预算验证该路径。
func TestManifestSemBudgetTimeout(t *testing.T) {
	f, master, _ := buildTestVault(t, true)
	v := New(f, f, master, Config{Paths: []string{"backup"}})
	if err := v.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer v.Stop()

	old := manifestReadTimeout
	manifestReadTimeout = 300 * time.Millisecond
	defer func() { manifestReadTimeout = old }()

	// 占满全局额度
	globalManifestSem <- struct{}{}
	globalManifestSem <- struct{}{}
	defer func() {
		<-globalManifestSem
		<-globalManifestSem
	}()

	done := make(chan struct{})
	go func() {
		v.scan(context.Background(), "backup", false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("额度等待应在预算超时后退出（2s 内），不得傻等")
	}
	// S3（RV-2026-11-20-05）：超时不得静默——①告警含"排队超时"；②lastScan 已缩短
	//（1 分钟短重试生效，锁住不变量）
	if w := v.Warning(); !strings.Contains(w, "加载超时") {
		t.Errorf("超时应产生非空告警，got %q", w)
	}
	v.mu.RLock()
	due := time.Since(v.containers["backup"].lastScan) >= scanTTL-scanRetryShort
	v.mu.RUnlock()
	if !due {
		t.Error("有告警的扫描应把下次触发提前到 1 分钟后（短重试未生效）")
	}
}

// ============ 2026-12-30 清单读取失败保留旧树（审核方案 §6）测试 ============

const testManifestPath = "/backup/dir1/_mc/manifest.mcf"

// assertOldTreeIntact 旧虚拟树完整保留（可列出、可播放、_mc 仍 403）
func assertOldTreeIntact(t *testing.T, v *Vault) {
	t.Helper()
	objs, err := v.List(context.Background(), "/backup/dir1/电影")
	if err != nil || len(objs) != 1 || objs[0].Name != "a.mkv" || objs[0].IsDir {
		t.Fatalf("旧树应完整保留（/电影/a.mkv），got err=%v objs=%+v", err, objs)
	}
	if _, err := v.List(context.Background(), "/backup/dir1/_mc"); !errors.Is(err, driver.ErrForbidden) {
		t.Fatalf("_mc 仍应 403，got %v", err)
	}
}

// assertTreeCleared 虚拟树按原安全逻辑清空（_mc 仍 403）
func assertTreeCleared(t *testing.T, v *Vault) {
	t.Helper()
	objs, err := v.List(context.Background(), "/backup/dir1")
	if err != nil || len(objs) != 0 {
		t.Fatalf("虚拟树应清空，got err=%v objs=%+v", err, objs)
	}
	if _, err := v.List(context.Background(), "/backup/dir1/_mc"); !errors.Is(err, driver.ErrForbidden) {
		t.Fatalf("_mc 仍应 403，got %v", err)
	}
}

func assertReadFailKeptWarning(t *testing.T, v *Vault) {
	t.Helper()
	w := v.Warning()
	if !strings.Contains(w, "加密清单读取失败") || !strings.Contains(w, "保留上次结果") {
		t.Fatalf("告警应为读取失败且保留上次结果，got %q", w)
	}
	if strings.Contains(w, "校验失败") {
		t.Fatalf("不得误报校验失败，got %q", w)
	}
}

func assertCorruptWarning(t *testing.T, v *Vault) {
	t.Helper()
	if w := v.Warning(); !strings.Contains(w, "加密清单校验失败") {
		t.Fatalf("告警应为校验失败，got %q", w)
	}
}

func setCDNManifest(cdn *rangeCDN, data []byte) {
	cdn.byPath[testManifestPath] = data
}

// buildLargeValidManifestBytes 构造一个合法的清单，其密文 >128 KiB（配合 CDN 短窗口触发多次 Range 响应）
func buildLargeValidManifestBytes(t *testing.T, master []byte) []byte {
	t.Helper()
	rnd := rand.New(rand.NewSource(42))
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	randStr := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rnd.Intn(len(alphabet))]
		}
		return string(b)
	}
	m := &Manifest{V: 1, Dirs: []string{"/d"}}
	for i := 0; i < 3000; i++ {
		name := randStr(64)
		fid := randStr(26)
		m.Files = append(m.Files, Entry{
			Path: "/d/" + name + ".bin", Name: name + ".bin", Size: 123, MTime: 1,
			FileID: fid, Obj: "_mc/o/aa/bb/" + fid + ".bin",
			HeaderSHA256: strings.Repeat("0", 64), SHA256: strings.Repeat("0", 64),
		})
	}
	var mf bytes.Buffer
	if err := SaveManifest(&mf, ManifestKey(master), m); err != nil {
		t.Fatal(err)
	}
	if mf.Len() <= 128<<10 {
		t.Fatalf("测试构造的清单密文过小: %d B（需 >128 KiB）", mf.Len())
	}
	return mf.Bytes()
}

// sealedGarbageManifest 用正确清单密钥 GCM 加密“非 gzip 明文”：GCM 成功、gzip 失败。
func sealedGarbageManifest(t *testing.T, master []byte, plainLen int) []byte {
	t.Helper()
	nonce := bytes.Repeat([]byte{0x11}, 12)
	ct, err := seal(ManifestKey(master), nonce, bytes.Repeat([]byte{0xAB}, plainLen), nil)
	if err != nil {
		t.Fatal(err)
	}
	return append(append([]byte(nil), nonce...), ct...)
}

func testURLMaster() []byte { return bytes.Repeat([]byte{0x6B}, 32) }

func TestVaultManifestReadFailureKeepsOldTree(t *testing.T) {
	v, _, cdn, plain, _ := buildURLVault(t, 4)
	defer v.Stop()
	assertOldTreeIntact(t, v)

	// 持续 403：换签名重试一次仍失败 → 读取失败（A 类）
	cdn.fail403.Store(true)
	v.scan(context.Background(), "backup", false)
	assertOldTreeIntact(t, v)
	assertReadFailKeptWarning(t, v)

	// 恢复网络后，旧树的文件仍可正常播放
	cdn.fail403.Store(false)
	link, err := v.Link(context.Background(), "/backup/dir1/电影/a.mkv")
	if err != nil {
		t.Fatalf("旧树保留后 Link 应成功: %v", err)
	}
	got, err := io.ReadAll(link.Reader)
	link.Reader.Close()
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("旧树文件内容不符: err=%v", err)
	}
}

func TestVaultManifestTruncatedKeepsOldTree(t *testing.T) {
	v, _, cdn, _, _ := buildURLVault(t, 4)
	defer v.Stop()
	assertOldTreeIntact(t, v)

	cdn.truncateAlways.Store(true)
	v.scan(context.Background(), "backup", false)
	assertOldTreeIntact(t, v)
	assertReadFailKeptWarning(t, v)
}

func TestVaultManifestTotalMismatchKeepsOldTree(t *testing.T) {
	v, _, cdn, _, _ := buildURLVault(t, 4)
	defer v.Stop()
	assertOldTreeIntact(t, v)

	// >128 KiB 对象 + 短窗口触发多响应；第二次响应总长与第一次矛盾 → 上游错误（A 类）
	big := make([]byte, 200<<10)
	setCDNManifest(cdn, big)
	cdn.requests.Store(0) // 让序号从本次扫描开始（etag/total 序号按请求累计）
	cdn.shortWindow.Store(true)
	cdn.totalAfterFirst.Store(int64(len(big) + 100))
	before := cdn.requests.Load()
	v.scan(context.Background(), "backup", false)
	if cdn.requests.Load()-before < 2 {
		t.Fatal("测试应触发至少 2 次数据响应（总长矛盾前提）")
	}
	assertOldTreeIntact(t, v)
	assertReadFailKeptWarning(t, v)
}

func TestVaultManifestCorruptClearsTree(t *testing.T) {
	v, _, cdn, _, _ := buildURLVault(t, 4)
	defer v.Stop()
	assertOldTreeIntact(t, v)

	// 完整长度的密文被篡改 → GCM 认证失败；单响应、总长一致、版本可确认 → B 类清空树
	mf := append([]byte(nil), cdn.byPath[testManifestPath]...)
	mf[len(mf)-1] ^= 0xFF
	setCDNManifest(cdn, mf)
	v.scan(context.Background(), "backup", false)
	assertTreeCleared(t, v)
	assertCorruptWarning(t, v)
}

func TestVaultManifestPostAuthInvalidClearsTree(t *testing.T) {
	v, _, cdn, _, _ := buildURLVault(t, 4)
	defer v.Stop()
	assertOldTreeIntact(t, v)

	// GCM 成功但 gzip 非法 → 确认内容无效 → B 类清空树
	setCDNManifest(cdn, sealedGarbageManifest(t, testURLMaster(), 128))
	v.scan(context.Background(), "backup", false)
	assertTreeCleared(t, v)
	assertCorruptWarning(t, v)
}

func TestVaultManifestVersionConflictPriority(t *testing.T) {
	master := testURLMaster()

	t.Run("conflict_and_gcm_ok_gzip_invalid_keeps_tree", func(t *testing.T) {
		// 审核要求专项：不同有效强 ETag + GCM 成功 + gzip/JSON 非法 → 冲突优先于格式错误，仍保留旧树
		v, _, cdn, _, _ := buildURLVault(t, 4)
		defer v.Stop()
		assertOldTreeIntact(t, v)
		setCDNManifest(cdn, sealedGarbageManifest(t, master, 200<<10))
		cdn.requests.Store(0)
		cdn.shortWindow.Store(true)
		cdn.etagVal.Store(`"v1"`)
		cdn.etagAfterFirst.Store(`"v2"`)
		v.scan(context.Background(), "backup", false)
		assertOldTreeIntact(t, v)
		assertReadFailKeptWarning(t, v)
	})

	t.Run("conflict_and_valid_manifest_rejects_install", func(t *testing.T) {
		// 强 ETag 冲突 + GCM/gzip/JSON 全通过（合法清单）→ 仍拒绝安装新树，保留旧树
		v, _, cdn, _, _ := buildURLVault(t, 4)
		defer v.Stop()
		assertOldTreeIntact(t, v)
		setCDNManifest(cdn, buildLargeValidManifestBytes(t, master))
		cdn.requests.Store(0)
		cdn.shortWindow.Store(true)
		cdn.etagVal.Store(`"v1"`)
		cdn.etagAfterFirst.Store(`"v2"`)
		v.scan(context.Background(), "backup", false)
		assertOldTreeIntact(t, v)
		assertReadFailKeptWarning(t, v)
	})

	t.Run("weak_etag_multi_gcm_fail_keeps_tree", func(t *testing.T) {
		// 多响应、弱 ETag（即使相同）+ GCM 失败 → 版本无法确认 → A 类保留旧树
		v, _, cdn, _, _ := buildURLVault(t, 4)
		defer v.Stop()
		assertOldTreeIntact(t, v)
		blob := sealedGarbageManifest(t, master, 200<<10)
		blob[len(blob)-1] ^= 0xFF // GCM 认证失败
		setCDNManifest(cdn, blob)
		cdn.shortWindow.Store(true)
		cdn.etagVal.Store(`W/"v1"`)
		v.scan(context.Background(), "backup", false)
		assertOldTreeIntact(t, v)
		assertReadFailKeptWarning(t, v)
	})

	t.Run("missing_etag_multi_valid_adopts", func(t *testing.T) {
		// 多响应、无 ETag：版本无法确认，但 GCM/gzip/JSON 全部成功 → 正常采用新清单
		v, _, cdn, _, _ := buildURLVault(t, 4)
		defer v.Stop()
		assertOldTreeIntact(t, v)
		setCDNManifest(cdn, buildLargeValidManifestBytes(t, master))
		cdn.shortWindow.Store(true) // 无 ETag 头（不设置 etagVal）
		v.scan(context.Background(), "backup", false)
		objs, err := v.List(context.Background(), "/backup/dir1")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		foundD := false
		for _, o := range objs {
			if o.Name == "d" && o.IsDir {
				foundD = true
			}
			if o.Name == "电影" {
				t.Errorf("旧树应被新清单替换，仍见旧目录: %+v", objs)
			}
		}
		if !foundD {
			t.Fatalf("合法多响应无 ETag 清单应正常采用（应见新目录 d），got %+v", objs)
		}
		if w := v.Warning(); w != "" {
			t.Errorf("成功采用不应留告警: %q", w)
		}
	})
}

func TestVaultManifestOversizePriority(t *testing.T) {
	oldTimeout := manifestReadTimeout
	manifestReadTimeout = 30 * time.Second // 16 MiB 读取在 -race 下可能超过默认 5s 预算
	defer func() { manifestReadTimeout = oldTimeout }()
	v, _, cdn, _, _ := buildURLVault(t, 4)
	defer v.Stop()
	assertOldTreeIntact(t, v)

	// >16 MiB 硬上限 + 强 ETag 冲突同时存在：按优先级 ① 仍归 B 清空树；读取止步于 MaxManifestSize+1
	setCDNManifest(cdn, make([]byte, MaxManifestSize+1))
	cdn.requests.Store(0)
	cdn.etagVal.Store(`"v1"`)
	cdn.etagAfterFirst.Store(`"v2"`)
	before := cdn.requests.Load()
	v.scan(context.Background(), "backup", false)
	if cdn.requests.Load()-before < 2 {
		t.Fatal("测试应触发多次响应（超限 + 冲突前提）")
	}
	assertTreeCleared(t, v)
	assertCorruptWarning(t, v)
}

func TestVaultStatReaderCompleteness(t *testing.T) {
	flipManifest := func(f *fakeRaw) {
		mf := append([]byte(nil), f.files["backup/dir1/_mc/manifest.mcf"]...)
		mf[len(mf)-1] ^= 0xFF
		f.files["backup/dir1/_mc/manifest.mcf"] = mf
	}

	t.Run("stat_ok_auth_fail_clears_tree", func(t *testing.T) {
		f, master, _ := buildTestVault(t, true)
		f.statReader = true // Stat().Size() 与实际字节数相等
		v := newTestVault(t, f, master, 4)
		defer v.Stop()
		assertOldTreeIntact(t, v)
		flipManifest(f)
		v.scan(context.Background(), "backup", false)
		assertTreeCleared(t, v)
		assertCorruptWarning(t, v)
	})

	t.Run("stat_mismatch_auth_fail_keeps_tree", func(t *testing.T) {
		f, master, _ := buildTestVault(t, true)
		f.statReader = true
		v := newTestVault(t, f, master, 4)
		defer v.Stop()
		assertOldTreeIntact(t, v)
		flipManifest(f)
		f.statSizeDelta = 1 // 实读字节数 != Stat 大小 → 完整性无法确认
		v.scan(context.Background(), "backup", false)
		assertOldTreeIntact(t, v)
		assertReadFailKeptWarning(t, v)
	})

	t.Run("stat_mismatch_success_rejects_install", func(t *testing.T) {
		f, master, _ := buildTestVault(t, true)
		f.statReader = true
		v := newTestVault(t, f, master, 4)
		defer v.Stop()
		assertOldTreeIntact(t, v)
		f.statSizeDelta = 1 // 合法清单但大小核对不一致 → 拒绝安装，保留旧树
		v.scan(context.Background(), "backup", false)
		assertOldTreeIntact(t, v)
		assertReadFailKeptWarning(t, v)
	})

	t.Run("no_stat_capability_auth_fail_keeps_tree", func(t *testing.T) {
		f, master, _ := buildTestVault(t, true)
		v := newTestVault(t, f, master, 4) // memReader 无 Stat()
		defer v.Stop()
		assertOldTreeIntact(t, v)
		flipManifest(f)
		v.scan(context.Background(), "backup", false)
		assertOldTreeIntact(t, v)
		assertReadFailKeptWarning(t, v)
	})
}

func TestVaultFirstScanFailureKinds(t *testing.T) {
	t.Run("first_scan_corrupt_stat_ok_clears_tree", func(t *testing.T) {
		f, master, _ := buildTestVault(t, true)
		f.statReader = true
		mf := append([]byte(nil), f.files["backup/dir1/_mc/manifest.mcf"]...)
		mf[len(mf)-1] ^= 0xFF
		f.files["backup/dir1/_mc/manifest.mcf"] = mf
		v := newTestVault(t, f, master, 4)
		defer v.Stop()
		assertTreeCleared(t, v)
		assertCorruptWarning(t, v)
	})

	t.Run("first_scan_no_stat_unverified_keeps_empty_with_read_warning", func(t *testing.T) {
		f, master, _ := buildTestVault(t, true)
		f.files["backup/dir1/_mc/manifest.mcf"] = []byte("garbage-not-a-manifest")
		v := newTestVault(t, f, master, 4)
		defer v.Stop()
		assertTreeCleared(t, v)
		if w := v.Warning(); !strings.Contains(w, "加密清单读取失败") || !strings.Contains(w, "暂时显示为空") {
			t.Fatalf("首次扫描无 Stat 认证前失败应为读取失败告警，got %q", w)
		}
	})
}

// fillReader 先输出 n 个零字节，然后返回 err；用于上限优先测试（LimitReader 不应再触发后续读）
type fillReader struct {
	remaining int
	err       error
}

func (r *fillReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, r.err
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 0
	}
	r.remaining -= n
	return n, nil
}

func TestLoadManifestSumErrorKinds(t *testing.T) {
	// 读取错误 → manifestReadError
	if _, _, _, err := LoadManifestSum(&fillReader{remaining: 0, err: errors.New("boom")}, nil); err == nil {
		t.Fatal("应返回读取错误")
	} else {
		var e *manifestReadError
		if !errors.As(err, &e) {
			t.Fatalf("应为 manifestReadError，got %T %v", err, err)
		}
	}

	// 密文过短 → manifestUnverifiedError
	if _, _, _, err := LoadManifestSum(bytes.NewReader([]byte("short")), nil); err == nil {
		t.Fatal("应返回过短错误")
	} else {
		var e *manifestUnverifiedError
		if !errors.As(err, &e) {
			t.Fatalf("应为 manifestUnverifiedError，got %T %v", err, err)
		}
	}

	// GCM 认证失败 → manifestUnverifiedError
	bad := sealedGarbageManifest(t, testURLMaster(), 100)
	bad[len(bad)-1] ^= 0xFF
	if _, _, _, err := LoadManifestSum(bytes.NewReader(bad), ManifestKey(testURLMaster())); err == nil {
		t.Fatal("应返回解密失败")
	} else {
		var e *manifestUnverifiedError
		if !errors.As(err, &e) {
			t.Fatalf("应为 manifestUnverifiedError，got %T %v", err, err)
		}
	}

	// GCM 成功但 gzip 非法 → manifestInvalidError
	if _, _, _, err := LoadManifestSum(bytes.NewReader(sealedGarbageManifest(t, testURLMaster(), 100)), ManifestKey(testURLMaster())); err == nil {
		t.Fatal("应返回 gzip 解析失败")
	} else {
		var e *manifestInvalidError
		if !errors.As(err, &e) {
			t.Fatalf("应为 manifestInvalidError，got %T %v", err, err)
		}
	}

	// P1：>16 MiB 上限优先（后续读取错误不再触发），且读取停在 MaxManifestSize+1
	fr := &fillReader{remaining: MaxManifestSize + 100, err: errors.New("later")}
	cr := &countingReader{r: fr}
	if _, _, _, err := LoadManifestSum(cr, nil); err == nil {
		t.Fatal("应返回超限错误")
	} else {
		var e *manifestInvalidError
		if !errors.As(err, &e) {
			t.Fatalf("超限应为 manifestInvalidError，got %T %v", err, err)
		}
	}
	if cr.n != MaxManifestSize+1 {
		t.Fatalf("超限读取应止步于 MaxManifestSize+1，实际 %d", cr.n)
	}
}

func TestSanitizeLogErr(t *testing.T) {
	long := strings.Repeat("长", 250)
	err := errors.New(`Get "https://user:pass@cdn.example.com/p?Signature=secret&Expires=123#frag": ` + long)
	got := sanitizeLogErr(err)
	for _, bad := range []string{"user:pass", "Signature=secret", "Expires=123", "frag"} {
		if strings.Contains(got, bad) {
			t.Errorf("脱敏后不应含 %q: %s", bad, got)
		}
	}
	if !strings.Contains(got, "https://cdn.example.com/p?<已脱敏>") {
		t.Errorf("URL 主体应保留且查询串已脱敏: %s", got)
	}
	if len([]rune(got)) > 201 {
		t.Errorf("脱敏后应限长 ≤200 字符（+省略号），实际 %d", len([]rune(got)))
	}
	if sanitizeLogErr(nil) != "" {
		t.Error("nil 错误应返回空串")
	}
}
