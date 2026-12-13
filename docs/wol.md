# 远程开机（Wake-on-LAN）指导文档

> 定位：本文面向电脑新手，按「照着做也能走通」的详细程度编写——讲清思路和关键点，
> 给出可直接参考的配置示例，并解释每一步在做什么。文中所有 IP、MAC、菜单 ID
> 均为占位符或明显伪造的示例值，**必须替换为你自己的实际值**。
>
> 功能入口：mini-cloud 管理页（`/admin`）的「远程开机」卡片；配置格式与规则见
> [docs/design-v1.3.1.md §5](design-v1.3.1.md)（`wake.json`）。

## 0. 名词小抄（先认识几个词，后面不再解释）

| 名词 | 一句话解释 |
|---|---|
| BIOS | 主板上的最底层设置程序。开机过程中按某个键（常见 `Del`、`F2`、`F7`，因主板而异）进入，决定机器怎么启动 |
| UEFI | 新一代的 BIOS 工作模式；本文有一项设置需要在 BIOS 里选 UEFI |
| GRUB | Linux 的启动菜单程序。开机后先出现它，让你选进哪个系统 |
| boot.cfg | 一个只有一行的文本文件：`set default="<菜单ID>"`。GRUB 启动时读它来决定默认进哪个系统——这是「远程选系统」的核心 |
| nginx | 路由器上的网页服务器。我们让 nginx 把 boot.cfg 变成一个网址，GRUB 通过这个网址来读 |
| WOL / 魔术包 | Wake-on-LAN，网络唤醒：往关机机器的网卡发送一个特定格式的小包，机器就会开机 |
| etherwake | 路由器上的一个小工具，专门负责发送唤醒包 |
| SSH | 远程登录路由器命令行的方式（`ssh root@<router-ip>`） |
| opkg | OpenWrt 的软件安装命令，类似手机上的应用商店 |

## 1. 方案思路：两个机制 + 一个按钮

「远程选系统 + 远程开机」由两个独立机制组成：

1. **远程选系统**：目标机的 GRUB 启动时通过 `http` 模块向路由器请求纯文本配置
   `boot.cfg`（内容只有一行 `set default="<菜单ID>"`），GRUB 据此决定本次进入哪个系统。
   路由器用 nginx 静态托管该文件——关键点：响应头必须带 `Cache-Control: no-store`，
   否则 GRUB 或中间层可能读到旧值。
2. **远程开机**：路由器上的 `etherwake` 向 LAN 广播发送 WOL 魔术包。关键经验：
   **Windows 侧工具默认发单播，关机后 ARP 缓存失效导致送不到**；从路由器用
   `etherwake -b`（强制广播）可稳定唤醒。

最终效果：手机浏览器打开 mini-cloud 管理页，点「启动 <系统名>」按钮 → 程序按需写
`boot.cfg` + 发唤醒包 → 目标机进入所选系统，全程无需显示器键盘。

mini-cloud 在其中的角色：**只负责写 boot.cfg 和发唤醒包**，通过管理页上的
「远程开机」卡片提供按钮（前提是 `wake.json` 配置正确，见 §5）。nginx 托管与 GRUB
读取的关系由你手工搭好（§4.1、§7），这部分一次搭好、长期不变。

## 2. 前提清单

| 层 | 前提 | 说明 |
|---|---|---|
| 目标机 | BIOS 的 LAN BootROM 设为 UEFI | 让 GRUB 能看到网卡（`net_dhcp` 报 no network card found 就是这项没开） |
| 目标机 | 不支持 Secure Boot | GRUB 才能自由加载 `http` 模块。本例机器 BIOS 中无此选项（`msinfo32` 显示"不支持"）；**本方案未在开启 Secure Boot 的机器上验证**——先照原样操作，若 GRUB 加载 `http` 模块失败，再把关闭 Secure Boot 作为排查手段尝试，它不是所有机器的必须步骤 |
| 目标机 | 双系统都完成网卡 WOL 设置 | 从哪个系统关机，网卡就保持哪个系统的设置——只配一个系统，另一个系统关机后唤不醒 |
| 路由器 | nginx 在 80 端口托管 boot.cfg | 静态文件 + `no-store`；GRUB 经 HTTP 读取 |
| 路由器 | etherwake 可用 | 安装位置因固件而异（见 §4.3）；程序按配置的绝对路径调用 |
| 网络 | 仅内网使用 | 无端口转发/UPnP/DMZ，公网不可达 |

> 以上是**本方案实测通过的条件**（特定小主机 + 特定路由固件）。你的设备可能多一项
> 或少一项 BIOS 开关，按设备实际情况处理，方法不变。

## 3. 先准备这些值（后面反复要用）

把下表抄下来、换成你自己的值，再开始动手：

| 占位符 | 含义 | 怎么获取 |
|---|---|---|
| `<router-ip>` | 路由器的内网 IP | 路由器管理页面或 `ip -br addr`（路由器上） |
| `<target-mac>` | 目标机**有线网卡**的 MAC 地址 | 目标机进任一系统：Windows `ipconfig /all` 看"物理地址"；Ubuntu `ip -br link` 看 `link/ether`。示例：`AA:BB:CC:DD:EE:FF`（伪造值） |
| `<wol-interface>` | 路由器上目标机所在的 LAN 接口 | OpenWrt 常见是桥接口 `br-lan`；`brctl show` 或 `ip -br link` 确认 |
| `<ubuntu-menu-id>` | Ubuntu 在 GRUB 菜单里的 ID | §7.1，示例值可以是标题 `Ubuntu` |
| `<windows-grub-id>` | Windows 在 GRUB 菜单里的 ID | §7.1，形如 `osprober-efi-XXXXXXXX` |
| `<ubuntu-nic>` | Ubuntu 里有线网卡的名字 | Ubuntu 上 `ip -br link`，形如 `enp1s0`（因机器而异） |

## 4. 路由器端（三件事：托管 boot.cfg、安装 etherwake、验证）

以下命令均在路由器 SSH 里执行（`ssh root@<router-ip>`）。

### 4.1 nginx 托管 boot.cfg——具体改哪里

**第一步：找到 nginx 的配置文件。**

OpenWrt 上一般是 `/etc/nginx/nginx.conf`。不确定时执行：

```bash
nginx -t
```

输出的第一行会告诉你实际用的配置文件路径，类似：

```
nginx: the configuration file /etc/nginx/nginx.conf syntax is ok
```

**注意**：nginx 主配置里常通过 `include /etc/nginx/conf.d/*.conf;` 这类语句引入其他
文件，真正的 `server { }` 块可能就写在被 include 的文件里。新增配置要放到**实际处理
80 端口请求的那个 server 块**中——如果主文件里只看到 include，就顺着 include 的路径
去对应文件里找 `server { }`。

**第二步：先备份，再编辑。**

```bash
cp /etc/nginx/nginx.conf /etc/nginx/nginx.conf.bak.wol
vi /etc/nginx/nginx.conf
```

（习惯用 nano 的话把 `vi` 换成 `nano` 即可。）

**第三步：在 `server { }` 块里加一个 location。**

打开文件后，找到监听 80 端口的 `server {` 大括号块（通常里面已有 `listen 80;`）。
**新增的配置要放在这个 `server { }` 的大括号里面**，和已有的 `location` 并列——不要在
文件最外层，也不要加到别的 `server` 块里。示意如下：

```nginx
server {
    listen 80;
    ...（原有配置不动）...

    # ↓↓↓ 新增这一段：把 /grub/ 网址映射到 /data/grub/ 目录 ↓↓↓
    location /grub/ {
        alias /data/grub/;
        default_type text/plain;
        add_header Cache-Control "no-store";
    }
    # ↑↑↑ 新增这一段 ↑↑↑

    ...（原有其他 location 不动）...
}
```

每一行的意思：

- `location /grub/ { ... }`：当有人访问 `http://<router-ip>/grub/...` 时走这段规则；
- `alias /data/grub/;`：把这个网址映射到路由器上的 `/data/grub/` 目录
  （末尾的斜杠要保留）；
- `default_type text/plain;`：让文件以纯文本形式返回（GRUB 要的就是纯文本）；
- `add_header Cache-Control "no-store";`：告诉读取方「不要缓存，每次都取最新」——
  这是**远程选系统能切得动**的关键，少了这行可能读到旧值。

**第四步：校验，通过才重载。**

```bash
nginx -t && nginx -s reload
```

- `nginx -t` 必须显示 `syntax is ok` 和 `test is successful`，才会执行后面的重载；
- 如果报错，**不要重载**，先恢复备份，检查大括号是否配对、分号是否漏写：

```bash
cp /etc/nginx/nginx.conf.bak.wol /etc/nginx/nginx.conf
```

**第五步：建目录和初始文件。**

```bash
mkdir -p /data/grub
echo 'set default="<ubuntu-menu-id>"' > /data/grub/boot.cfg
cat /data/grub/boot.cfg
```

最后一行应看到 `set default="..."`。这行就是「下次默认启动的系统」，之后
mini-cloud 点按钮时会整体重写它。

**第六步：验证 HTTP 可访问。**

在局域网里**另一台**电脑（不要用路由器自己）执行：

```bash
curl -v http://<router-ip>/grub/boot.cfg
```

期望结果：

- `HTTP/1.1 200 OK`，无 301/302 跳转；
- `Content-Type: text/plain`；
- 响应体为 `set default="..."`；
- 无 `Content-Encoding: gzip`；
- 响应头里能看到 `Cache-Control: no-store`（这是远程选系统能切得动的关键，缺了要回头
  检查 §4.1 的 location 配置）。

> 持久化说明：在小米/红米固件下 `/data/grub/` 和 `/etc/nginx/nginx.conf` 重启、断电
> 均保留，只要不刷固件即可。

### 4.2 基础用法：不用网页，SSH 也能切换启动项

搭完上面的部分，「远程选系统」已经能用了：直接改写 boot.cfg 就是预设下次启动项。

```bash
# 下次启动进 Windows
echo 'set default="<windows-grub-id>"' > /data/grub/boot.cfg

# 下次启动进 Ubuntu
echo 'set default="<ubuntu-menu-id>"' > /data/grub/boot.cfg
```

配合 §4.3 的唤醒命令，就是最原始的「预设系统 + 远程开机」：

```bash
echo 'set default="<windows-grub-id>"' > /data/grub/boot.cfg
<实际绝对路径>/etherwake -b -i <wol-interface> <target-mac>
```

### 4.3 安装 etherwake

```bash
opkg update
opkg install etherwake
```

**关键点：安装位置因固件而异。** 举例——有的固件装完，可执行文件落在
`/data/usr/bin/` 这类**不在 PATH 中的自定目录**（本例 AX6 实测就在
`/data/usr/bin/etherwake`）；有的固件则需要显式指定安装到 `/data` 下（直接
`opkg install` 的默认落点未必可用，按你固件的实际行为确定）。用下面的命令定位：

```bash
find / -name "ether*" -type f 2>/dev/null
```

找到后记下**完整路径**——mini-cloud 不依赖 PATH，只要把实际绝对路径写进
`wake.json` 的 `etherwake_path` 即可，位置在哪都行。

安装后手动测试一次（目标机要先完成 §8 的网卡 WOL 设置，并处于关机状态）：

```bash
<实际绝对路径>/etherwake -b -i <wol-interface> <target-mac>
```

- `-b`：强制广播（见 §1 的单播教训）；
- `-i <wol-interface>`：指定从哪个接口发，通常是桥接口 `br-lan`；
- 最后是目标机 MAC。

目标机能开机即成功。**第一次测试失败别急**：先确认目标机是从「哪个系统」关机的、
那个系统是否已完成 §8 的设置（这是最常见的失败原因）。

## 5. 进阶层：mini-cloud 网页按钮（手机上点一下就行）

基础层跑通后，把「写 boot.cfg + 发唤醒包」交给 mini-cloud：管理页上出现「远程开机」
卡片，手机浏览器点一下即可，无需 SSH。

### 5.1 写 wake.json

`wake.json` 放在 mini-cloud 的 config.json **同目录**（按 `-config` 启动参数的实际
路径取目录拼接；按本项目的部署就是 `/data/mini-cloud/config/wake.json`）。完整示例：

```json
{
  "mac": "AA:BB:CC:DD:EE:FF",
  "wol_interface": "br-lan",
  "etherwake_path": "/data/usr/bin/etherwake",
  "boot_cfg": "/data/grub/boot.cfg",
  "menus": [
    { "name": "Ubuntu", "id": "Ubuntu" },
    { "name": "Windows", "id": "osprober-efi-XXXXXXXX" }
  ]
}
```

（`AA:BB:CC:DD:EE:FF`、`osprober-efi-XXXXXXXX` 都是伪造的示例值，换成 §3 抄下来的
实际值。）

字段说明：

| 字段 | 含义 | 要求 |
|---|---|---|
| `mac` | 目标机 MAC | 必须是标准 6 字节 MAC |
| `wol_interface` | 路由器 LAN 接口 | 字母数字和 `._-`，不以 `-` 开头，≤15 字符（如 `br-lan`） |
| `etherwake_path` | etherwake 的**绝对路径** | 文件必须存在且有执行权限 |
| `boot_cfg` | 路由器上 boot.cfg 的**绝对路径** | 与 §4.1 nginx 托管的目录一致 |
| `menus` | 按钮列表（1–4 个） | `name` 是按钮显示文字，`id` 是 GRUB 菜单 ID；两者均不得重复，`id` 仅限字母数字 `._-` |

### 5.2 行为规则（先看懂再配）

- 配置**每次打开管理页时现读现校验**：改完即生效，无需重启；`wake.json` 缺失、
  格式错误或 etherwake 不可用时，「远程开机」卡片**不显示**、功能静默关闭，
  其余功能不受影响（日志里有明确原因）。
- 点按钮 = 按需写 boot.cfg（内容没变则跳过写入）+ 发唤醒包；**无开机状态检测、
  无结果提示**——这是有意设计：从唤醒到能查机器需要时间，做检测没有意义。
- 使用规则只有一条：**人确认机器没开机才点**。机器开着时点 = 只设定下次启动项
  （有意的用法，不是故障）。
- 动作结果（成功/失败）只记在 mini-cloud 日志里，页面不显示。

## 6. 目标机 BIOS 设置

进入 BIOS（开机过程中按 `Del` 或 `F7`，因主板而异）：

1. 找到 **LAN BootROM**（不同 BIOS 可能叫 Network Stack、PXE 等），设为 **UEFI**。
   这是让 GRUB 能看到网卡的关键——没开的话，GRUB 里 `net_dhcp` 会报
   `no network card found`。
2. 若存在 **Wake on LAN** 相关选项，设为 `Enabled`。
3. 若存在 **Deep S5**（深度关机省电）选项，设为 `Disabled`——否则关机后网卡可能
   连待机电都断掉，唤不醒。

> 本例机器 BIOS 中没有 Secure Boot 选项，`msinfo32` 显示"不支持"，因此无需关闭，
> GRUB 加载 `http` 模块不受签名限制。**如果你的机器开启着 Secure Boot，本方案未验证**
> ——先照原样操作；若 GRUB 加载 `http` 模块失败，再把关闭 Secure Boot 作为排查手段试一次。

## 7. 目标机 Ubuntu：让 GRUB 能读网上的 boot.cfg

### 7.1 先找到菜单 ID

在 Ubuntu 里执行：

```bash
sudo grep -n "menuentry" /boot/grub/grub.cfg | head -20
```

输出里找两类行（下面是示意，实际值不同）：

```
menuentry 'Ubuntu' --class ubuntu ... $menuentry_id_option 'gnulinux-simple-<UUID>' {
menuentry 'Windows Boot Manager (on /dev/sdXn)' ... $menuentry_id_option 'osprober-efi-XXXXXXXX' {
```

- Ubuntu 项：`menuentry_id_option` 的值，或者直接用标题 `Ubuntu`；
- Windows 项（来自 os-prober 扫描，标题含 `Windows Boot Manager`）：
  `menuentry_id_option` 的值，形如 `osprober-efi-XXXXXXXX`。

**用 ID 或标题，不用数字序号**——序号随内核更新、菜单项增删而漂移。
重装 Windows / 重新分区后 Windows 的 ID 会变，需要重新获取并更新 `wake.json`。

### 7.2 创建 GRUB 网络脚本

新建一个脚本文件（需要 sudo）：

```bash
sudo nano /etc/grub.d/09-network
```

内容如下（把 `<router-ip>` 换成实际值）：

```sh
#!/usr/bin/env sh
cat << EOF
insmod net
insmod http
net_dhcp
if source (http,<router-ip>)/grub/boot.cfg; then
    true
else
    set default=0
fi
EOF
```

逐行解释：

- `insmod net` / `insmod http`：加载 GRUB 的网络模块和 HTTP 模块；
- `net_dhcp`：让 GRUB 通过 DHCP 自动获取 IP（GRUB 用的是网卡自己的 DHCP，与系统无关）；
- `source (http,<router-ip>)/grub/boot.cfg`：从路由器读回 boot.cfg，里面的
  `set default=...` 立即生效；
- `if ... else set default=0`：HTTP 读取失败时回退到默认第一项（Ubuntu），
  保证断网时机器不会卡在启动。

用 nano 的话：按 `Ctrl+O` 保存、回车确认文件名，`Ctrl+X` 退出。

### 7.3 赋权并更新 GRUB

```bash
sudo chmod +x /etc/grub.d/09-network
sudo update-grub
```

### 7.4 和 grub-reboot 的优先级（理解即可）

`/etc/grub.d/` 里的脚本按文件序号执行：`00_header` 先执行（处理 `grub-reboot` 设置的
`next_entry`），`09-network` 后执行。因此 **HTTP 读到的 `set default` 会覆盖
`grub-reboot` 的 `next_entry`（HTTP 优先）**。

建议 `/etc/default/grub` 保持简单：

```bash
GRUB_DEFAULT=0
GRUB_TIMEOUT=10
```

这样逻辑最清晰，没有 `saved_entry` 残留干扰。

## 8. 两个系统的网卡 WOL 设置（缺一不可）

**两个系统都必须配**：无论当前在哪个系统关机，下次都要能被路由器唤醒。

### 8.1 Windows

#### 第一步：关闭「快速启动」（必须先做）

Windows 的「快速启动」本质是混合关机（休眠内核 + 用户会话），会让网卡在「关机」后
失去 WOL 监听状态——**表现就是"从睡眠能唤醒、从关机不能"**。这是 WOL 失效最常见的
原因之一，必须在配置驱动前先关闭。

操作路径：控制面板 → 硬件和声音 → 电源选项 → 选择电源按钮的功能 →
「更改当前不可用的设置」→ 在"关机设置"下**取消勾选"启用快速启动(推荐)"** → 保存修改。

> 关闭后，Windows 的"关机"才是真正的彻底关机，网卡才能保持 WOL 监听。

#### 第二步：安装网卡厂商的官方完整驱动

Windows 自带通用驱动常常不提供「电源管理」选项卡（那正是 WOL 开关所在），需要安装
厂商官方**完整版**驱动。本例机器是 Realtek 板载千兆网卡（设备管理器里显示为
Realtek PCIe GbE Family Controller）；你的机器可能是别的网卡，方法相同：

1. 设备管理器 → 网络适配器，记下有线网卡的型号；
2. 去厂商官网（本例是 Realtek 官网）搜索该型号；
3. 选择对应系统的 **NDIS** 完整安装包——**务必选带 NDIS 字样的完整安装程序**，
   不要选精简版，也不要用第三方"驱动精灵"类工具的精简包；
4. 解压后右键以管理员身份运行 `setup.exe`，装完**重启机器**。

#### 第三步：打开唤醒开关

**电源管理选项卡**：设备管理器 → 有线网卡 → 属性 → 电源管理：

- ✅ 允许此设备唤醒计算机
- ✅ 只允许魔术数据包唤醒计算机

**高级选项卡**：确认以下项为 `Enabled`（名称因驱动版本略有差异）：

- **Shutdown Wake-On-Lan**（关机网络唤醒）
- **Wake on Magic Packet**（魔术封包唤醒）
- **Energy-Efficient Ethernet**（节能以太网）→ 建议设为 `Disabled`

#### 第四步：验证

管理员 PowerShell 运行：

```powershell
powercfg /devicequery wake_armed
```

输出列表中出现你的有线网卡名字，即代表 Windows 侧唤醒通道已打通。

### 8.2 Ubuntu

Ubuntu 默认 `Wake-on: d`（禁用），需要用 Netplan 持久化开启。

**第一步：查看配置文件叫什么。**

```bash
ls /etc/netplan/
```

通常叫 `00-installer-config.yaml` 或 `50-cloud-init.yaml`，以实际为准。

**第二步：先备份，再编辑。**

```bash
sudo cp /etc/netplan/50-cloud-init.yaml /etc/netplan/50-cloud-init.yaml.bak
sudo nano /etc/netplan/50-cloud-init.yaml
```

（文件名换成上一步实际看到的。）**不要用下面的示例内容整个覆盖原文件**——只在你现有
配置的基础上增改；改坏了可以用备份恢复。

**第三步：在网卡下级加入 `wakeonlan: true`。**

```yaml
network:
  ethernets:
    enp1s0:
      dhcp4: true
      wakeonlan: true
  version: 2
```

- `enp1s0` 换成你的实际网卡名（`ip -br link` 查看）；
- **YAML 对缩进敏感：必须用空格对齐，不能用 Tab**；
- 若原本配置了静态 IP，保留原有 `addresses`、`routes` 等参数，只在网卡名下同级
  加入 `wakeonlan: true` 这一行即可。

**第四步：应用并验证。**

```bash
sudo netplan apply
sudo ethtool enp1s0 | grep -i wake
```

输出里应为 **`Wake-on: g`**（g = 已启用魔术包唤醒）。此时执行
`sudo shutdown -h now` 关机，即可从路由器唤醒。

> 若 `netplan apply` 后仍显示 `d`，可改用 systemd 服务方式：
> 创建 `/etc/systemd/system/wol@.service`，内容
> `ExecStart=/sbin/ethtool -s %I wol g`（`[Unit]`/`[Service]`/`[Install]` 段按常规写），
> 然后 `sudo systemctl enable --now wol@enp1s0.service`。

## 9. 上电整体测试（按顺序来，一次只验证一件事）

配置全部完成后，按这个顺序测试，出问题时容易定位：

1. **Windows 侧唤醒测试**：进 Windows → 正常关机 → 路由器上执行
   `<etherwake 路径> -b -i <wol-interface> <target-mac>` → 机器应开机。
2. **Ubuntu 侧唤醒测试**：进 Ubuntu → 正常关机 → 同样发一次唤醒包 → 应开机。
   （两个系统分开测——只通一个，说明另一个系统的网卡设置没生效。）
3. **远程选系统测试**：目标机保持关机，SSH 到路由器执行
   `echo 'set default="<windows-grub-id>"' > /data/grub/boot.cfg`，再发唤醒包 →
   应进入 Windows；改回 Ubuntu 再测一次。
4. **mini-cloud 网页测试**：目标机关机，手机打开管理页 → 点「启动 <系统名>」→
   看目标机进入对应系统。第一次建议对着 mini-cloud 日志看（日志里会记
   「启动配置已更新/已一致」和「唤醒包已发送」）。

## 10. 常见坑与排错

### 10.1 GRUB 与启动项

| 现象 | 原因 | 处置 |
|---|---|---|
| GRUB 报 `net_dhcp` no network card found / `net_ls_addr` 无输出 | BIOS 未向 GRUB 暴露网卡 | BIOS 的 LAN BootROM 设为 UEFI |
| `source (http,...)` 执行后没有任何输出 | 成功时本来就不打印，属正常 | 在 GRUB 命令行用 `cat (http,<router-ip>)/grub/boot.cfg` 验证内容 |
| 唤醒了但进错系统 | boot.cfg 未真正写入或读到旧值 | `curl` 路由器上的 boot.cfg 核对内容；确认 nginx 托管处有 `no-store` |
| 改了 boot.cfg 但 GRUB 没反应 | 读的是旧值 / 改错文件 | 确认 GRUB 脚本里的地址与实际 nginx 托管路径一致；`curl` 看返回内容 |

### 10.2 WOL 与网卡

| 现象 | 原因 | 处置 |
|---|---|---|
| Windows 设备管理器里网卡没有「电源管理」选项卡 | 通用驱动不提供 WOL 接口 | 安装网卡厂商官方完整 NDIS 驱动（§8.1 第二步） |
| Windows 从睡眠能唤醒、从关机不能 | 「快速启动」还开着 | 电源选项取消勾选"启用快速启动"（§8.1 第一步） |
| 从 Windows 关机后唤不醒、从 Ubuntu 关机也唤不醒 | 两个系统的网卡设置都没生效 | 按 §8 两个系统分别配、分别测 |
| 从 Windows 侧工具能发但唤不醒，路由器能唤醒 | 工具默认单播，关机后 ARP 失效 | 从路由器用 `etherwake -b` 广播发 |
| 彻底断电（停电/拔电源）后第一次唤醒失败 | 主板电容放空，网卡还没初始化 WOL 状态 | 手动开机进任一系统并正常关机一次，之后恢复 |
| 关机后网口指示灯熄灭，以为没戏 | 灯灭不代表没有待机供电 | 实测 WOL 仍可能正常工作，不要以灯判断 |

### 10.3 nginx 与托管

| 现象 | 原因 | 处置 |
|---|---|---|
| `nginx -t` 报错 | 配置语法错误（漏分号、大括号不配对等） | **先恢复备份**再重来：`cp /etc/nginx/nginx.conf.bak.wol /etc/nginx/nginx.conf` |
| `curl http://<router-ip>/grub/boot.cfg` 返回 404 | 配置没重载 / location 加错位置 | `nginx -s reload`；确认 location 在监听 80 的 `server { }` 块内 |
| `curl` 返回 301/302 | 请求被其他规则接走 | 检查是否有同前缀的 location 抢先匹配 |

### 10.4 mini-cloud 管理页

| 现象 | 原因 | 处置 |
|---|---|---|
| 管理页没有「远程开机」卡片 | wake.json 缺失/无效，或 etherwake 路径不对 | 看 mini-cloud 日志（有明确原因：解析失败/路径不可访问） |
| 点按钮没反应 | 正常——设计如此，无结果提示 | 看日志：启动配置已更新/已一致 + 唤醒包已发送；再看机器是否开机 |
| 配置改了但卡片没出现 | 改错位置 | wake.json 必须在 config.json 同目录，且每次打开管理页现读——刷新即可，不用重启 |

## 11. 已知限制

- **仅内网**：无端口转发/UPnP/DMZ，公网不可达（安全前提）；
- **无开机状态检测**：机器已开机时点按钮，唤醒包无副作用、启动配置改为所选
  （下次开机生效）；
- **WOL 依赖路由器**：两个系统都必须完成网卡 WOL 配置（§8），否则对应系统关机后
  无法唤醒；
- **菜单 ID 会变**：重装系统/重新分区后更新 `wake.json` 即可，无需重启程序；
- **彻底断电后的首次通电**：需手动开机一次（见 §10.2 最后两行）。

## 12. 完整能力清单（搭完后你能做什么）

| 能力 | 方式 |
|---|---|
| 远程操作 Ubuntu | SSH |
| 远程操作 Windows | RDP（内网） |
| 远程切换启动项（命令行） | SSH 改 `/data/grub/boot.cfg` |
| 远程切换启动项 + 开机（网页） | mini-cloud 管理页「远程开机」卡片 |
| 无头开机进指定系统 | GRUB 读 HTTP 上的 boot.cfg |
| 远程开机（WOL） | 路由器 `etherwake -b -i <wol-interface>` |
| 公网安全 | 无端口转发/UPnP/DMZ，仅内网可达 |
