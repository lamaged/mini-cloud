package wake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrDisabled 功能未启用（wake.json 缺失/无效或 etherwake 不可用）——管理页对应 404
var ErrDisabled = errors.New("远程开机功能未启用")

// ErrMenuNotFound 菜单名不存在——管理页对应 400
var ErrMenuNotFound = errors.New("未找到该启动项")

// Waker 远程开机动作入口。动作层互斥（P2-3）：
// 读 boot.cfg → 按需写 → 发 etherwake 三步在 mu 内串行执行，互不交错。
type Waker struct {
	dir string // config.json 所在目录（wake.json 与其同目录）

	mu sync.Mutex // 动作层互斥锁（P2-3）

	// 启用状态转换日志（P2-2）：现读现校验、不缓存为运行时状态；
	// 仅状态变化时记一行日志，避免每次渲染刷屏。首次调用必然记录（启动日志）。
	stateMu     sync.Mutex
	lastEnabled bool
	lastReason  string
}

// NewWaker 创建动作入口；dir 为 config.json 所在目录
func NewWaker(dir string) *Waker {
	return &Waker{dir: dir}
}

// Card 现读现校验，返回管理页卡片数据；未启用返回 nil（状态转换时记日志）。
func (w *Waker) Card() *Card {
	cfg, err := Load(w.dir)
	w.logTransition(err)
	if err != nil {
		return nil
	}
	names := make([]string, len(cfg.Menus))
	for i := range cfg.Menus {
		names[i] = cfg.Menus[i].Name
	}
	return &Card{Menus: names}
}

// logTransition 启用状态（含未启用原因）变化时记一行日志
func (w *Waker) logTransition(err error) {
	reason := ""
	if err != nil {
		reason = err.Error()
	}
	enabled := err == nil

	w.stateMu.Lock()
	if enabled == w.lastEnabled && reason == w.lastReason {
		w.stateMu.Unlock()
		return
	}
	w.lastEnabled, w.lastReason = enabled, reason
	w.stateMu.Unlock()

	if enabled {
		slog.Info("远程开机功能已启用")
	} else {
		slog.Warn("远程开机功能未启用（管理页不显示远程开机卡片）", "原因", reason)
	}
}

// Wake 执行唤醒动作：现读配置（不信任页面渲染时的旧状态）→ 按 name 找菜单 →
// 动作层互斥内（写 boot.cfg 按需 → etherwake）。
// boot.cfg 写失败不发唤醒包；动作结果（含 etherwake 执行失败）只记日志、
// 不返回错误——页面不回显（PM 拍板）。仅两种协议错误返回：
// ErrDisabled（未启用→404）、ErrMenuNotFound（菜单不存在→400）。
func (w *Waker) Wake(menu string) error {
	cfg, err := Load(w.dir)
	if err != nil {
		slog.Warn("远程开机请求被拒绝：功能未启用", "原因", err)
		return ErrDisabled
	}
	m, ok := findMenu(cfg, menu)
	if !ok {
		slog.Warn("远程开机请求被拒绝：菜单名不存在", "menu", menu)
		return ErrMenuNotFound
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	// 1. 按需写 boot.cfg（P1-3：本功能独占管理的专用片段，内容一致跳过；
	//    写失败 → 不发唤醒包——启动项未就绪时不唤醒）
	written, err := writeBootCfg(cfg.BootCfg, m.ID)
	if err != nil {
		slog.Error("写启动配置失败，未发送唤醒包", "file", cfg.BootCfg, "menu", m.Name, "err", err)
		return nil
	}
	if written {
		slog.Info("启动配置已更新", "file", cfg.BootCfg, "menu", m.Name)
	} else {
		slog.Info("启动配置已一致，跳过写入", "file", cfg.BootCfg, "menu", m.Name)
	}

	// 2. 发送唤醒包：绝对路径 + 逐参数传递不经 shell（命令注入防护）；
	//    5 秒超时不重试；结果（含失败）只记日志
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, cfg.EtherwakePath,
		"-b", "-i", cfg.WolInterface, cfg.MacAddr.String()).CombinedOutput()
	if err != nil {
		slog.Error("唤醒包发送失败", "menu", m.Name, "err", err, "output", strings.TrimSpace(string(out)))
	} else {
		slog.Info("唤醒包已发送", "menu", m.Name)
	}
	return nil
}

// findMenu 按 name 查菜单（name 已校验唯一）
func findMenu(cfg *Config, name string) (Menu, bool) {
	for _, m := range cfg.Menus {
		if m.Name == name {
			return m, true
		}
	}
	return Menu{}, false
}

// writeBootCfg 保证 boot_cfg 内容为一行 set default="<id>"。
// 内容一致（TrimSpace 比较）→ 不写，返回 written=false；
// 不一致或文件不存在 → 同目录临时文件 + 0644 + rename 原子覆盖。
func writeBootCfg(path, id string) (written bool, err error) {
	want := "set default=\"" + id + "\"\n"
	if cur, rerr := os.ReadFile(path); rerr == nil {
		if strings.TrimSpace(string(cur)) == strings.TrimSpace(want) {
			return false, nil
		}
	} else if !os.IsNotExist(rerr) {
		return false, fmt.Errorf("读取启动配置失败: %w", rerr)
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".boot-cfg-*.tmp")
	if err != nil {
		return false, fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			os.Remove(tmpName) // rename 成功后 tmpName 置空；清理仅针对失败路径
		}
	}()
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return false, fmt.Errorf("设置临时文件权限失败: %w", err)
	}
	if _, err := tmp.WriteString(want); err != nil {
		tmp.Close()
		return false, fmt.Errorf("写临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return false, fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return false, fmt.Errorf("覆盖启动配置失败: %w", err)
	}
	tmpName = "" // 已改名成功，defer 不再清理
	return true, nil
}
