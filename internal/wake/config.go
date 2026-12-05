// Package wake 提供远程开机辅助功能（v1.3.1，docs/design-v1.3.1.md）：
// 读取 wake.json（与 config.json 同目录）并校验，按需写 GRUB 启动配置片段，
// 调用 etherwake 发送唤醒包。无开机状态检测、无结果回显（PM 拍板 2026-12-05）。
package wake

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// ConfigFileName 辅助功能配置文件固定文件名（与 config.json 同目录）
const ConfigFileName = "wake.json"

// Menu 一个 GRUB 启动项按钮
type Menu struct {
	Name string `json:"name"` // 按钮文字（页面显示「启动 <name>」）
	ID   string `json:"id"`   // GRUB menuentry ID
}

// Config wake.json 内容（MacAddr 为校验后的解析结果，不来自 JSON）
type Config struct {
	Mac           string `json:"mac"`
	WolInterface  string `json:"wol_interface"`
	EtherwakePath string `json:"etherwake_path"`
	BootCfg       string `json:"boot_cfg"`
	Menus         []Menu `json:"menus"`

	MacAddr net.HardwareAddr // 校验后的 MAC（必须 6 字节标准 Ethernet MAC）
}

// Card 管理页卡片数据（仅按钮文字；id 不出现在页面）
type Card struct {
	Menus []string // 按钮文字，与配置顺序一致
}

// Load 现读现校验 dir 目录下的 wake.json（dir = config.json 所在目录）。
// 文件缺失、JSON 解析失败或任一校验规则不满足均返回错误（= 功能不启用）。
func Load(dir string) (*Config, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ConfigFileName))
	if err != nil {
		return nil, fmt.Errorf("读取 %s 失败: %w", ConfigFileName, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", ConfigFileName, err)
	}
	if err := validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// validate 校验配置（任一失败 → 功能不启用；只记日志、不影响主程序）
func validate(c *Config) error {
	// mac：net.ParseMAC 且必须 6 字节标准 Ethernet MAC（P2-1）
	hw, err := net.ParseMAC(c.Mac)
	if err != nil || len(hw) != 6 {
		return fmt.Errorf("mac 无效（需标准 6 字节 Ethernet MAC）: %q", c.Mac)
	}
	c.MacAddr = hw

	// wol_interface：字符集白名单 + 不以 - 开头 + 长度 ≤ 15（IFNAMSIZ），
	// 防无效接口名与命令参数歧义（P2-1）
	if !validIface(c.WolInterface) {
		return fmt.Errorf("wol_interface 无效（仅限字母/数字/._-，不以 - 开头，≤15 字符）: %q", c.WolInterface)
	}

	// etherwake_path：绝对路径 + 存在 + 普通文件 + 有执行权限位
	//（审核建议：stat 本身不能证明可执行——检查权限位；最终以实际执行结果为准）
	if c.EtherwakePath == "" || !filepath.IsAbs(c.EtherwakePath) {
		return fmt.Errorf("etherwake_path 必须为绝对路径: %q", c.EtherwakePath)
	}
	info, err := os.Stat(c.EtherwakePath)
	if err != nil {
		return fmt.Errorf("etherwake_path 不可访问: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("etherwake_path 不是普通文件: %s", c.EtherwakePath)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("etherwake_path 不可执行: %s", c.EtherwakePath)
	}

	// boot_cfg：绝对路径 + 所在目录存在（文件本身允许暂不存在，写入时创建）
	if c.BootCfg == "" || !filepath.IsAbs(c.BootCfg) {
		return fmt.Errorf("boot_cfg 必须为绝对路径: %q", c.BootCfg)
	}
	if st, err := os.Stat(filepath.Dir(c.BootCfg)); err != nil || !st.IsDir() {
		return fmt.Errorf("boot_cfg 所在目录不存在: %s", filepath.Dir(c.BootCfg))
	}

	// menus：1–4 项；name/id 非空；name 与 id 各自唯一
	//（id 唯一为审核建议：防两个按钮实际选择同一启动项造成配置歧义）
	if len(c.Menus) == 0 || len(c.Menus) > 4 {
		return fmt.Errorf("menus 数量需为 1–4 项，当前 %d", len(c.Menus))
	}
	names := make(map[string]bool, len(c.Menus))
	ids := make(map[string]bool, len(c.Menus))
	for i, m := range c.Menus {
		if m.Name == "" {
			return fmt.Errorf("menus[%d].name 为空", i)
		}
		if m.ID == "" {
			return fmt.Errorf("menus[%d].id 为空（name=%q）", i, m.Name)
		}
		if !validGRUBID(m.ID) {
			return fmt.Errorf("menus[%d].id 含不允许的字符（仅限字母/数字/._-）: %q", i, m.ID)
		}
		if names[m.Name] {
			return fmt.Errorf("menus 中 name 重复: %q", m.Name)
		}
		if ids[m.ID] {
			return fmt.Errorf("menus 中 id 重复: %q", m.ID)
		}
		names[m.Name], ids[m.ID] = true, true
	}
	return nil
}

// validIface 接口名白名单：字母/数字/._-，不以 - 开头，长度 ≤ 15
func validIface(s string) bool {
	if s == "" || len(s) > 15 || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// validGRUBID GRUB menuentry ID 严格白名单（P2-1）：从根上杜绝双引号、
// 反斜杠、$、空白等 GRUB 双引号字符串内特殊字符，保证写入内容语法安全
func validGRUBID(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
