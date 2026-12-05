package wake

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// wakeEnv 构造测试环境：临时目录 + 可执行的假 etherwake 脚本（内容可定制）
type wakeEnv struct {
	dir     string // config.json 所在目录（wake.json 同目录）
	ewPath  string // 假 etherwake 路径
	bootCfg string // boot_cfg 路径（父目录已创建）
	bootDir string
}

func newWakeEnv(t *testing.T, ewScript string) *wakeEnv {
	t.Helper()
	dir := t.TempDir()
	ew := filepath.Join(dir, "bin", "etherwake")
	bootDir := filepath.Join(dir, "grub")
	if err := os.MkdirAll(filepath.Dir(ew), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "#!/bin/sh\nexit 0\n"
	if ewScript != "" {
		content = ewScript
	}
	if err := os.WriteFile(ew, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return &wakeEnv{dir: dir, ewPath: ew, bootCfg: filepath.Join(bootDir, "boot.cfg"), bootDir: bootDir}
}

// writeConfig 写入 wake.json（cfgJSON 中的 <EW>/<CFG> 占位符替换为实际路径）
func (e *wakeEnv) writeConfig(t *testing.T, cfgJSON string) {
	t.Helper()
	cfgJSON = strings.ReplaceAll(cfgJSON, "<EW>", e.ewPath)
	cfgJSON = strings.ReplaceAll(cfgJSON, "<CFG>", e.bootCfg)
	if err := os.WriteFile(filepath.Join(e.dir, ConfigFileName), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

func validJSON() string {
	return `{
  "mac": "AA:BB:CC:DD:EE:FF",
  "wol_interface": "br-lan",
  "etherwake_path": "<EW>",
  "boot_cfg": "<CFG>",
  "menus": [{"name":"Ubuntu","id":"ubuntu"},{"name":"Windows","id":"win-11"}]
}`
}

// mutate 把 JSON 中 old 精确替换为 new（测试用例构造辅助）
func mutate(json, old, new string) string {
	if !strings.Contains(json, old) {
		panic("mutate: 原串不存在: " + old)
	}
	return strings.Replace(json, old, new, 1)
}

// TestLoadValidation 表驱动：每条校验规则一条用例（P2-1）
func TestLoadValidation(t *testing.T) {
	cases := []struct {
		name    string
		cfg     string // "" = 不写 wake.json
		wantErr string // 期望错误子串；"" = 通过
	}{
		{"合法配置", validJSON(), ""},
		{"配置文件缺失", "", "读取"},
		{"JSON 解析失败", `{bad`, "解析"},
		{"mac 非法格式", mutate(validJSON(), `"mac": "AA:BB:CC:DD:EE:FF"`, `"mac": "not-a-mac"`), "mac 无效"},
		{"mac 非 6 字节", mutate(validJSON(), `"mac": "AA:BB:CC:DD:EE:FF"`, `"mac": "AA:BB"`), "mac 无效"},
		{"wol_interface 为空", mutate(validJSON(), `"wol_interface": "br-lan"`, `"wol_interface": ""`), "wol_interface 无效"},
		{"wol_interface 以 - 开头", mutate(validJSON(), `"wol_interface": "br-lan"`, `"wol_interface": "-x"`), "wol_interface 无效"},
		{"wol_interface 含空格", mutate(validJSON(), `"wol_interface": "br-lan"`, `"wol_interface": "br lan"`), "wol_interface 无效"},
		{"wol_interface 超长", mutate(validJSON(), `"wol_interface": "br-lan"`, `"wol_interface": "abcdefghijklmnop"`), "wol_interface 无效"},
		{"etherwake_path 相对路径", mutate(validJSON(), `"etherwake_path": "<EW>"`, `"etherwake_path": "bin/etherwake"`), "绝对路径"},
		{"etherwake_path 不存在", mutate(validJSON(), `"etherwake_path": "<EW>"`, `"etherwake_path": "/no/such/etherwake"`), "不可访问"},
		{"etherwake_path 是目录", mutate(validJSON(), `"etherwake_path": "<EW>"`, `"etherwake_path": "<CFGDIR>"`), "不是普通文件"},
		{"etherwake_path 无执行位", mutate(validJSON(), `"etherwake_path": "<EW>"`, `"etherwake_path": "<EW0644>"`), "不可执行"},
		{"boot_cfg 相对路径", mutate(validJSON(), `"boot_cfg": "<CFG>"`, `"boot_cfg": "grub/boot.cfg"`), "绝对路径"},
		{"boot_cfg 父目录不存在", mutate(validJSON(), `"boot_cfg": "<CFG>"`, `"boot_cfg": "/no/such/dir/boot.cfg"`), "所在目录不存在"},
		{"menus 为空", mutate(validJSON(), `"menus": [{"name":"Ubuntu","id":"ubuntu"},{"name":"Windows","id":"win-11"}]`, `"menus": []`), "1–4"},
		{"name 为空", mutate(validJSON(), `{"name":"Ubuntu","id":"ubuntu"}`, `{"name":"","id":"ubuntu"}`), "name 为空"},
		{"id 为空", mutate(validJSON(), `{"name":"Ubuntu","id":"ubuntu"}`, `{"name":"Ubuntu","id":""}`), "id 为空"},
		{"name 重复", mutate(validJSON(), `{"name":"Windows","id":"win-11"}`, `{"name":"Ubuntu","id":"win-11"}`), "name 重复"},
		{"id 重复", mutate(validJSON(), `{"name":"Windows","id":"win-11"}`, `{"name":"Windows","id":"ubuntu"}`), "id 重复"},
		{"id 含双引号", mutate(validJSON(), `"id":"ubuntu"`, `"id":"ubu\"ntu"`), "不允许的字符"},
		{"id 含空格", mutate(validJSON(), `"id":"ubuntu"`, `"id":"ubu ntu"`), "不允许的字符"},
		{"id 含美元符", mutate(validJSON(), `"id":"ubuntu"`, `"id":"ubu$ntu"`), "不允许的字符"},
		{"id 含反斜杠", mutate(validJSON(), `"id":"ubuntu"`, `"id":"ubu\\\\ntu"`), "不允许的字符"},
		{"id 含换行", mutate(validJSON(), `"id":"ubuntu"`, `"id":"ubu\\ntu"`), "不允许的字符"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newWakeEnv(t, "")
			if c.cfg != "" {
				// 特殊占位符：<CFGDIR> = boot_cfg 父目录；<EW0644> = 无执行位的副本
				cfgJSON := strings.ReplaceAll(c.cfg, "<CFGDIR>", env.bootDir)
				ew0644 := env.ewPath + "-noexec"
				if err := os.WriteFile(ew0644, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				cfgJSON = strings.ReplaceAll(cfgJSON, "<EW0644>", ew0644)
				env.writeConfig(t, cfgJSON)
			}
			_, err := Load(env.dir)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("期望通过，got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("期望错误含 %q，got %v", c.wantErr, err)
			}
		})
	}

	// menus 超 4 项：单独构造（在合法 JSON 基础上替换为 5 项）
	t.Run("menus 超 4 项", func(t *testing.T) {
		env := newWakeEnv(t, "")
		menus := `"menus": [` +
			`{"name":"A","id":"a"},{"name":"B","id":"b"},{"name":"C","id":"c"},` +
			`{"name":"D","id":"d"},{"name":"E","id":"e"}]`
		base := validJSON()
		base = strings.Replace(base,
			`"menus": [{"name":"Ubuntu","id":"ubuntu"},{"name":"Windows","id":"win-11"}]`, menus, 1)
		env.writeConfig(t, base)
		if _, err := Load(env.dir); err == nil || !strings.Contains(err.Error(), "1–4") {
			t.Fatalf("期望 1–4 项错误，got %v", err)
		}
	})
}

// TestLoadOK 合法配置：字段解析正确（含 MacAddr 6 字节）
func TestLoadOK(t *testing.T) {
	env := newWakeEnv(t, "")
	env.writeConfig(t, validJSON())
	cfg, err := Load(env.dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MacAddr.String() != "aa:bb:cc:dd:ee:ff" {
		t.Errorf("MacAddr = %v", cfg.MacAddr)
	}
	if len(cfg.Menus) != 2 || cfg.Menus[0].Name != "Ubuntu" || cfg.Menus[1].ID != "win-11" {
		t.Errorf("Menus 解析不符: %+v", cfg.Menus)
	}
}

// TestCard 卡片数据：启用时返回按钮名列表；未启用返回 nil
func TestCard(t *testing.T) {
	env := newWakeEnv(t, "")
	w := NewWaker(env.dir)

	if card := w.Card(); card != nil {
		t.Fatalf("无配置时应返回 nil，got %+v", card)
	}

	env.writeConfig(t, validJSON())
	card := w.Card()
	if card == nil {
		t.Fatal("启用后应返回卡片")
	}
	if len(card.Menus) != 2 || card.Menus[0] != "Ubuntu" || card.Menus[1] != "Windows" {
		t.Errorf("卡片菜单 = %v", card.Menus)
	}
}

// TestCardLogsOnlyOnTransition 启用状态转换日志（P2-2）：仅状态或原因变化时记一行
func TestCardLogsOnlyOnTransition(t *testing.T) {
	env := newWakeEnv(t, "")
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	w := NewWaker(env.dir)
	w.Card() // 未启用（首查必记）
	w.Card() // 状态未变，不记
	env.writeConfig(t, validJSON())
	w.Card() // 转启用，记
	w.Card() // 状态未变，不记
	os.Remove(filepath.Join(env.dir, ConfigFileName))
	w.Card() // 转未启用（状态变化，记——虽然原因与首次相同）
	os.WriteFile(filepath.Join(env.dir, ConfigFileName), []byte(`{bad`), 0o644)
	w.Card() // 原因变化（解析失败），记

	got := buf.String()
	if n := strings.Count(got, "已启用"); n != 1 {
		t.Errorf("期望 1 条启用日志，got %d:\n%s", n, got)
	}
	if n := strings.Count(got, "未启用"); n != 3 {
		t.Errorf("期望 3 条未启用日志（首次 + 转回 + 原因变化），got %d:\n%s", n, got)
	}
}

// TestWriteBootCfg 原子写语义（P1-3）
func TestWriteBootCfg(t *testing.T) {
	t.Run("不存在则创建", func(t *testing.T) {
		env := newWakeEnv(t, "")
		written, err := writeBootCfg(env.bootCfg, "ubuntu")
		if err != nil || !written {
			t.Fatalf("written=%v err=%v", written, err)
		}
		got, _ := os.ReadFile(env.bootCfg)
		if string(got) != "set default=\"ubuntu\"\n" {
			t.Errorf("内容 = %q", got)
		}
		if st, _ := os.Stat(env.bootCfg); st.Mode().Perm() != 0o644 {
			t.Errorf("权限 = %v，期望 0644", st.Mode().Perm())
		}
	})

	t.Run("内容一致跳过", func(t *testing.T) {
		env := newWakeEnv(t, "")
		if err := os.WriteFile(env.bootCfg, []byte("  set default=\"ubuntu\"  \n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Stat(env.bootCfg)
		written, err := writeBootCfg(env.bootCfg, "ubuntu")
		if err != nil || written {
			t.Fatalf("written=%v err=%v", written, err)
		}
		after, _ := os.Stat(env.bootCfg)
		if !before.ModTime().Equal(after.ModTime()) {
			t.Errorf("跳过写入时 mtime 不应变化")
		}
	})

	t.Run("不一致则覆盖", func(t *testing.T) {
		env := newWakeEnv(t, "")
		if err := os.WriteFile(env.bootCfg, []byte("set default=\"win-11\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		written, err := writeBootCfg(env.bootCfg, "ubuntu")
		if err != nil || !written {
			t.Fatalf("written=%v err=%v", written, err)
		}
		got, _ := os.ReadFile(env.bootCfg)
		if string(got) != "set default=\"ubuntu\"\n" {
			t.Errorf("内容 = %q", got)
		}
	})

	t.Run("目标为目录报错", func(t *testing.T) {
		env := newWakeEnv(t, "")
		if _, err := writeBootCfg(env.bootDir, "ubuntu"); err == nil {
			t.Fatal("目标为目录应报错")
		}
	})

	t.Run("父目录被删报错", func(t *testing.T) {
		env := newWakeEnv(t, "")
		if err := os.RemoveAll(env.bootDir); err != nil {
			t.Fatal(err)
		}
		if _, err := writeBootCfg(env.bootCfg, "ubuntu"); err == nil {
			t.Fatal("父目录不存在应报错")
		}
	})
}

// TestWakeFlow 唤醒动作全流程（假 etherwake 记录调用参数与次数）
func TestWakeFlow(t *testing.T) {
	env := newWakeEnv(t, "")
	logPath := filepath.Join(env.dir, "ew.log")
	// 假 etherwake：把收到的参数逐行追加到日志
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %s\n", logPath)
	if err := os.WriteFile(env.ewPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env.writeConfig(t, validJSON())
	w := NewWaker(env.dir)

	ewLog := func() string {
		b, err := os.ReadFile(logPath)
		if err != nil {
			return ""
		}
		return string(b)
	}

	t.Run("未启用", func(t *testing.T) {
		w2 := NewWaker(filepath.Join(env.dir, "nonexist"))
		if err := w2.Wake("Ubuntu"); err != ErrDisabled {
			t.Fatalf("期望 ErrDisabled，got %v", err)
		}
	})

	t.Run("菜单不存在", func(t *testing.T) {
		if err := w.Wake("NoSuch"); err != ErrMenuNotFound {
			t.Fatalf("期望 ErrMenuNotFound，got %v", err)
		}
		if ewLog() != "" {
			t.Errorf("菜单不存在时不应调用 etherwake")
		}
	})

	t.Run("成功发送", func(t *testing.T) {
		if err := w.Wake("Ubuntu"); err != nil {
			t.Fatalf("Wake = %v", err)
		}
		got, _ := os.ReadFile(env.bootCfg)
		if string(got) != "set default=\"ubuntu\"\n" {
			t.Errorf("boot.cfg = %q", got)
		}
		if ewLog() != "-b -i br-lan aa:bb:cc:dd:ee:ff\n" {
			t.Errorf("etherwake 调用 = %q", ewLog())
		}
	})

	t.Run("已一致再点不重写", func(t *testing.T) {
		before, _ := os.Stat(env.bootCfg)
		if err := w.Wake("Ubuntu"); err != nil {
			t.Fatalf("Wake = %v", err)
		}
		after, _ := os.Stat(env.bootCfg)
		if !before.ModTime().Equal(after.ModTime()) {
			t.Errorf("启动配置已一致时不应重写")
		}
		if n := strings.Count(ewLog(), "-b -i br-lan"); n != 2 {
			t.Errorf("第二次点击仍应发唤醒包，当前调用 %d 次", n)
		}
	})

	t.Run("etherwake 失败仍回 nil", func(t *testing.T) {
		env2 := newWakeEnv(t, "#!/bin/sh\nexit 1\n")
		env2.writeConfig(t, validJSON())
		if err := NewWaker(env2.dir).Wake("Ubuntu"); err != nil {
			t.Fatalf("etherwake 失败应只记日志，Wake = %v", err)
		}
		if _, err := os.Stat(env2.bootCfg); err != nil {
			t.Errorf("etherwake 失败不应影响 boot.cfg 写入: %v", err)
		}
	})

	t.Run("boot.cfg 写失败不发唤醒包", func(t *testing.T) {
		// boot_cfg 指向一个目录（Load 校验只查父目录存在，能通过）→ 写入必失败
		env3 := newWakeEnv(t, "")
		log3 := filepath.Join(env3.dir, "ew.log")
		script3 := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %s\n", log3)
		if err := os.WriteFile(env3.ewPath, []byte(script3), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgJSON := strings.Replace(validJSON(), "<CFG>", env3.bootDir, 1)
		env3.writeConfig(t, cfgJSON)
		if err := NewWaker(env3.dir).Wake("Ubuntu"); err != nil {
			t.Fatalf("写失败应只记日志，Wake = %v", err)
		}
		if b, _ := os.ReadFile(log3); len(b) != 0 {
			t.Errorf("写失败时不应调用 etherwake，got %q", b)
		}
	})
}

// TestWakeSerialized 动作层互斥（P2-3）：并发点击串行执行，不交错
func TestWakeSerialized(t *testing.T) {
	env := newWakeEnv(t, "")
	logPath := filepath.Join(env.dir, "ew.log")
	script := fmt.Sprintf("#!/bin/sh\necho start >> %s\nsleep 0.1\necho end >> %s\n", logPath, logPath)
	if err := os.WriteFile(env.ewPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := strings.Replace(validJSON(),
		`{"name":"Windows","id":"win-11"}`,
		`{"name":"Windows","id":"win-11"},{"name":"A","id":"a"},{"name":"B","id":"b"}`, 1)
	env.writeConfig(t, cfgJSON)
	w := NewWaker(env.dir)

	var wg sync.WaitGroup
	for _, m := range []string{"A", "B"} {
		wg.Add(1)
		go func(m string) {
			defer wg.Done()
			if err := w.Wake(m); err != nil {
				t.Errorf("Wake(%s) = %v", m, err)
			}
		}(m)
	}
	wg.Wait()

	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(b))
	// 无锁时会交错出 start start；有锁必为 start end start end
	if len(lines) != 4 || lines[0] != "start" || lines[1] != "end" || lines[2] != "start" || lines[3] != "end" {
		t.Errorf("并发调用未串行化，序列 = %v", lines)
	}
}
