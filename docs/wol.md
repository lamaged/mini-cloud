# 远程开机（Wake-on-LAN）指导文档

> 定位：**指导性文档**——讲思路、关键点与举例，不提供一步步的实操命令（具体操作按你自己的
> 设备与固件实际情况执行，命令细节以本地验证过的手册为准）。本文所有设备相关值均为占位符。
>
> 功能入口：mini-cloud 管理页（`/admin`）的「远程开机」卡片；配置格式与规则见
> [docs/design-v1.3.1.md §5](design-v1.3.1.md)（`wake.json`）。

## 1. 方案思路：两个机制

「远程选系统 + 远程开机」由两个独立机制组成：

1. **远程选系统**：目标机的 GRUB 启动时通过 `http` 模块向路由器请求一个纯文本配置文件
   `boot.cfg`（内容只有一行 `set default="<菜单ID>"`），GRUB 据此决定本次进入哪个系统。
   路由器用 nginx 静态托管该文件——关键点：响应头带 `Cache-Control: no-store`，否则
   GRUB/中间层可能读到旧值。
2. **远程开机**：路由器上的 `etherwake` 向 LAN 广播发送 WOL 魔术包。关键经验：
   **Windows 侧工具默认发单播，关机后 ARP 缓存失效导致送不到**；从路由器用
   `etherwake -b`（强制广播）可稳定唤醒。

最终效果：手机浏览器打开管理页，点「启动 <系统名>」按钮 → 程序按需写 `boot.cfg` +
发唤醒包 → 目标机进入所选系统，全程无需显示器键盘。

## 2. 前提清单

| 层 | 前提 | 说明 |
|---|---|---|
| 目标机 | BIOS 的 LAN BootROM 设为 UEFI | 让 GRUB 能看到网卡（`net_dhcp` 报 no network card found 就是这项没开） |
| 目标机 | 不支持 Secure Boot（`msinfo32` 可查） | GRUB 才能自由加载 `http` 模块 |
| 目标机 | 双系统都完成网卡 WOL 设置 | 从哪个系统关机，网卡就保持哪个系统的设置——只配一个系统，另一个系统关机后唤不醒 |
| 路由器 | nginx 在 80 端口托管 boot.cfg | 静态文件 + `no-store`；GRUB 经 HTTP 读取 |
| 路由器 | etherwake 可用 | 安装位置因固件而异（见 §4.2）；程序按配置的绝对路径调用 |
| 网络 | 仅内网使用 | 无端口转发/UPnP/DMZ，公网不可达 |

## 3. 目标机（客户端）关键点

### 3.1 GRUB 菜单 ID

- 在 Ubuntu 里 `grep menuentry /boot/grub/grub.cfg` 找各菜单项的 ID
  （`menuentry_id_option`；Windows 项来自 os-prober 扫描，形如 `osprober-efi-XXXX`）。
- **用 ID 或标题，不用数字序号**——序号随内核更新、菜单项增删而漂移。
- 重装 Windows / 重新分区后 Windows 的 ID 会变，需要重新获取并更新配置。

### 3.2 GRUB 网络脚本思路

在 `/etc/grub.d/` 加一个序号靠后的脚本，思路：

```
insmod net / insmod http → net_dhcp 拿 IP → source (http,<路由器IP>)/grub/boot.cfg
→ 失败则回退 set default=0（保证断网时不会卡在启动）
```

- `source` 成功时不打印信息，属正常；用 GRUB 命令行里 `cat (http,...)/grub/boot.cfg` 验证内容。
- **优先级**：`/etc/grub.d/` 按序号执行，网络脚本序号在后 → HTTP 读到的 `set default`
  会覆盖 `grub-reboot` 的 `next_entry`（HTTP 优先）。建议 `GRUB_DEFAULT=0` +
  `GRUB_TIMEOUT=10` 保持简单，无残留干扰。

### 3.3 双系统网卡 WOL 关键点

- **Windows**：设备管理器网卡属性里没有「电源管理」选项卡 = 通用驱动不提供 WOL 接口，
  需要装官方完整 NDIS 驱动；「从睡眠能唤醒、从关机不能」= 「快速启动」没关
  （电源选项 → 选择电源按钮的功能 → 取消勾选）。
- **Linux（Ubuntu）**：默认 Wake-on: d（禁用），需 Netplan 持久化 `wakeonlan: true`，
  并用 `ethtool` 确认显示 `g`。
- **彻底断电后的首次通电**：停电/拔电源后主板电容放空，恢复供电时网卡可能还没初始化
  WOL 状态，第一次唤醒可能失败——手动开机进任一系统并正常关机一次，之后恢复。
- 关机后网口指示灯熄灭**不代表**无待机供电，不要以此判断 WOL 不可用。

## 4. 路由器关键点

### 4.1 boot.cfg 托管

- 路由器的 nginx 以静态方式暴露 boot.cfg（如 `/grub/` → `/data/grub/`），
  响应头 `Cache-Control: no-store`。
- 程序只负责写这个文件（内容一行 `set default="<菜单ID>"`，原子替换）；
  GRUB/nginx 的读取关系不变。

### 4.2 etherwake 安装（关键点：位置因固件而异）

- **不同固件安装位置不同**：举例——有的固件直接安装后，可执行文件落在
  `/data/usr/bin/` 这类**不在 PATH 中的自定目录**；有的固件则需要显式指定安装到
  `/data` 下（直接 `opkg install` 的默认落点未必可用，按你固件的实际行为确定）。
  可用 `find / -name "ether*" -type f` 定位。
- 程序**不依赖 PATH**：只要把实际绝对路径写进 `wake.json` 的 `etherwake_path` 即可，
  位置在哪都行，路径对了就能用。
- 调用方式：`etherwake -b -i <LAN接口> <MAC>`——`-b` 强制广播（见 §1 的单播教训），
  接口通常是桥接口 `br-lan`。

### 4.3 mini-cloud 配置（进阶层）

- `wake.json` 放在 config.json 同目录（如 `/data/mini-cloud/config/wake.json`）；
  字段：`mac`（标准 6 字节 MAC）、`wol_interface`、`etherwake_path`（绝对路径）、
  `boot_cfg`（绝对路径）、`menus`（1–4 个按钮，`name` 显示文字 / `id` GRUB 菜单 ID，
  均不得重复；`id` 仅限字母数字 `._-`）。
- 配置缺失/无效或 etherwake 不存在 → 管理页不显示卡片、功能静默关闭，其余功能不受影响；
  每次打开管理页现读，改完即生效、无需重启。
- 点击按钮 = 按需写 boot.cfg + 发唤醒包；**无开机状态检测、无结果提示**（使用规则：
  人确认机器没开机才点）；机器开着时点 = 只设定下次启动项（有意支持的用法）。

## 5. 常见坑与排错

| 现象 | 原因 | 处置 |
|---|---|---|
| Windows 侧工具唤不醒、路由器能唤醒 | 工具发单播，关机后 ARP 失效 | 从路由器用 `etherwake -b` 广播发 |
| 唤醒了但进错系统 | boot.cfg 未真正写入或读到旧值 | `curl` 路由器上的 boot.cfg 核对内容；确认托管处 `no-store` |
| GRUB 报 no network card found | BIOS 未向 GRUB 暴露网卡 | BIOS LAN BootROM 设 UEFI |
| 管理页没有「远程开机」卡片 | wake.json 缺失/无效或 etherwake 路径不对 | 看 mini-cloud 日志（有明确原因：解析失败/路径不可访问） |
| 点按钮没反应 | 正常——设计如此，无结果提示 | 看日志：启动配置已更新/已一致 + 唤醒包已发送；再看机器是否开机 |

## 6. 已知限制

- **仅内网**：无端口转发/UPnP/DMZ，公网不可达（安全前提）；
- **无开机状态检测**：机器已开机时点按钮，唤醒包无副作用、启动配置改为所选
  （下次开机生效）；
- **WOL 依赖路由器**：两个系统都必须完成网卡 WOL 配置（§3.3），否则对应系统关机后无法唤醒；
- **菜单 ID 会变**：重装系统后更新 `wake.json` 即可，无需重启程序。
