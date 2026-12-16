# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## 项目概述

Mini Cloud WebDAV 网关 —— 一个只读 WebDAV 桥接服务，将国内云盘（天翼 `tianyi`、移动 `mobile`、百度 `baidu`，另有 `local` 本地文件系统驱动）统一暴露为 WebDAV 服务，专为资源受限的路由器（OpenWrt ARM64）设计。纯 Go 标准库实现（`go 1.22+`），零外部依赖，无 Makefile、无 CI。代码注释与面向用户的字符串均为中文。

**开发环境是 x86 Ubuntu 虚机，真实运行设备是红米 AX6（OpenWrt ARM64）**：性能数据（AES-GCM、代理吞吐）必须以 AX6 实测为准；发版/真机验收必须用静态交叉编译（CGO_ENABLED=0）。

**进行中的路线**（详见 [docs/design.md](docs/design.md)、[docs/design-v1.3.0.md](docs/design-v1.3.0.md) 与 [docs/design-v1.3.1.md](docs/design-v1.3.1.md)）：
- v1.2.0-beta：已真机验收，≥1 个月观察期（起点 2026-11-19）后升正式版；master 已按 PM 拍板回退冻结，开发继续在 feature 分支。
- v1.3.0-beta：批 1（启动隔离 + 状态红绿灯 + 百度凭证通道）+ 批 2（一键授权 oob 手工回填 + 刷新链路加固 + 管理页重启服务）闸门①–⑤ 全通过、已打 tag；≥1 个月观察后升正式版；百度加密（D）仍单列后议。
- v1.3.1-beta：远程开机（/admin 卡片 + wake.json）+ 设备时区 + 网页移动端适配 + 首页管理链接简化 + 弃用 UPX 改名 mini-cloud-arm64；闸门①–⑥ 全通过、已打 tag，进入 ≥1 个月观察期（起点 2026-12-16），独立观察、不影响 v1.3.0 观察期。

开发与审核流程见 [docs/process.md](docs/process.md)：角色分工（PM 非程序员，对话用交易语言）、10 条铁律、沟通协议、审核闭环（外部审核员每功能审一次）、6 道闸门、回滚策略。每个功能必须先过设计评审再写代码；进度与审核意见留痕在 PROGRESS.md / TODO.md。

## 常用命令

Go 工具链不在默认 PATH 中 —— 先 `source env.sh`（GOROOT/GOPATH 指向 `~/go`、`~/go-path`，按本机实际路径调整）。

```bash
source ./env.sh

# 构建与运行
go build -o mini-cloud .
./mini-cloud -config config.json        # -debug 调试日志，-quiet 仅警告和错误日志

# 交叉编译（OpenWrt ARM64 路由器，发版/真机验收必用）
# 不用 UPX（PM 拍板 2026-12-13：AX6 /data 为 UBIFS 实时压缩，UPX 反而占满自身大小且付解压代价）；
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o mini-cloud-arm64 .

# 加密工具 Windows 版（铁律 5 跨平台：云盘上传在 Windows，每次发版必交付）
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o mcrypt.exe ./cmd/mcrypt/

# 测试（提交前跑 -race；云盘驱动用 httptest 假服务器，不得使用真实凭证）
go vet ./...
go test ./... -race
go test ./internal/webdav -run TestXxx   # 运行单个测试
```

如需访问外部网络，请按开发机本地笔记配置代理（代理地址属本机环境，不入库）。

## 架构

每个云盘挂载的请求链路：

```
main.go（Basic Auth、路由、根索引页）
  → webdav.Handler（OPTIONS / PROPFIND / GET / HEAD）
    → fs.CachedReader（目录 + 链接缓存）
      → fs.RetryReader（失败重试，"not found" 不重试）
        → drivers/<type>.Driver（List / Link）
          → 云盘 HTTP API
```

- `Driver` 接口（[internal/driver/driver.go](internal/driver/driver.go)）非常精简：`Name()`、`Init(ctx)`、`List(ctx, path)`、`Link(ctx, path)`。`List` 返回 `[]model.Obj`（Name/Size/ModTime/IsDir）；`Link` 返回 `model.Link`，且恰好只有两种模式之一：
  - `URL != ""` → handler 返回 302 重定向到云盘 CDN（天翼、移动）。客户端直连下载，无法转发 Range。
  - `Reader != nil` → handler 在服务端代理数据流，通过 `http.ServeContent` 支持 Range（百度，必须设置 `User-Agent: netdisk`）。`Link.StatusCode` 仅用于非 seekable 数据流（`streamReader`）；seekable Reader 的 200/206/416 由 `http.ServeContent` 依据 Range 自行计算。
- 可选能力接口（全部通过类型断言检测，**断言对象必须是原始驱动，不是包装层**）：
  - `TokenManager`（`NeedRefresh`/`RefreshToken` —— 仅百度实现；[internal/auth/watcher.go](internal/auth/watcher.go) 的后台维护器每 5 分钟轮询一次）。
  - `HealthReporter`（`Health() driver.DriverHealth`：Warning/ExpiresAt/AuthExpired 健康事实——移动云盘上报 authorization 过期/受限；**驱动只报事实，红黄黑由 main 的 MountRuntime 统一合成**，v1.3.0）。
  - `CredentialUpdater` —— 运行时更新凭证（移动 authorization、百度 refresh_token），服务 `/admin` 管理页；main 负责把新凭证持久化回 config.json（原子写 + .bak 备份）。百度（v1.3.0 批 1）：验证用无副作用 token 交换（不得碰客户端内存），最终 refresh_token 经保留键 `__refresh_token` 传递（config 写回与内存提交用同一最终值）；提交随代次 `credential_generation` +1。
- 中间件链，在 main.go 中为每个挂载构建：`fs.CachedReader`（[internal/fs/cache.go](internal/fs/cache.go)）目录缓存 TTL 30 秒、链接缓存 TTL 10 分钟，容量上限硬性约束（500 个目录 / 1000 个链接，淘汰最久未访问条目），5 分钟一次的清理 goroutine（通过 `Handler.Close()` 停止）；`fs.RetryReader`（[internal/fs/retry.go](internal/fs/retry.go)）最多重试 3 次、间隔 500ms，对包含 "not found"/"no such file"/"does not exist"/"cannot find" 的错误绝不重试。
- 挂载：`clouds` 配置数组的每一项对应一个挂载，路径为 `/<name>/`。`name` 同时是 URL 前缀，必须唯一；同一驱动类型配置多个实例是常态（如 天翼个人 + 天翼家庭）。根路径 `/` 的索引（HTML 页面 + PROPFIND）在 main.go 中合成，不属于 webdav 包。
- 辅助功能「远程开机」（v1.3.1，[internal/wake/](internal/wake/)，[docs/design-v1.3.1.md](docs/design-v1.3.1.md)）：并入主程序、接口挂 /admin（POST /admin/wake）——`wake.json` 与 config.json 同目录（按 `-config` 路径取目录拼接）、每次渲染/点击现读现校验；缺失/无效/etherwake 不可用即隐藏（卡片不渲染、动作 404），主功能零影响；无开机检测、无结果回显（PM 拍板）。管理页路由拆分条件（/admin、/admin/restart 门控；update/oauth 保持 hasUpdater；/admin/wake 始终注册）与首页「管理」链接条件见设计稿 §6.3。
- 云盘路径解析：逐级对照目录列表将路径解析为云盘原生 ID，每个驱动内部有 `path→ID` 内存缓存（见天翼/移动驱动的 `resolveFolderID`）。
- Vault（规划中，v1.0+）：包装层插在 CachedReader 之上、只拦截配置的 vault 路径（/backup、/Archive），其余路径原样委托 → 302 行为不变。`StartWatcher` 必须传原始驱动；Vault 与 CachedReader 不得实现 TokenManager/HealthReporter/CredentialUpdater。

## 认证与 token 状态

每个驱动将会话持久化到 `state/<挂载名>_token.json` —— 以挂载名为文件名，而非驱动类型。`state/` 与 `config.json` 已被 gitignore（含真实凭证）；`config.example.json` 是文档化模板。`conf.Load` 在配置文件不存在时自动创建默认配置，并将旧版单数 `cloud` 字段归一化为 `clouds`。

各驱动刷新策略因设计而异（见 README「设计决策」）：

- **天翼**：被动刷新 —— 仅当 API 返回 session 过期错误时才刷新；重试上限 1 次，防止无限递归。
- **移动**：启动期自动刷新（剩余有效期 <15 天时）+ 401 被动刷新——RCS token 滚动续期；刷新结果只写 `state` 缓存、**不回写 config**（config 是用户手动更新的入口真值源；启动时 config 与缓存按过期时间取较新者）；刷新失败或过期后驱动返回空目录 + 健康事实（红/黄），提示用户更新配置中的 `authorization`（v0.10.0 起改为网页直接更新，免 SSH）。
- **百度**：主动（5 分钟后台维护）+ 被动 —— 401 回调刷新 OAuth2 access token。

运行时安全网：每个驱动的 API `Client` 都有 `SetAuthRefreshCallback` 401 处理器。它**必须在 `Init()` 中、任何 early return 之前注册** —— 提交 5ab1f9d 修复过回调注册顺序导致的运行时 401 无法自救 bug。

驱动上的凭据字段由互斥锁保护，必须通过 getter/setter 访问（如百度的 `getRefreshToken`/`setRefreshToken`）—— 提交 be1c043 修复过相关数据竞争；请保持凭据状态受锁保护。

每次发版时，main.go 中的 `version` 常量与 README 变更记录同步更新。

## 文档

- README.md —— 产品文档、变更记录、设计决策。
- docs/design.md —— 功能设计文档（目标、接口、验收标准、里程碑）。
- docs/process.md —— 开发与审核流程（角色分工、铁律、沟通协议、审核闭环、6 道闸门、回滚策略）。
- PROGRESS.md —— 开发进度与审核意见处置（专业语言，外部审核员阅读）。
- TODO.md —— 待拍板事项、技术债、驳回待裁决。
- docs/vault-feasibility.md —— Vault 加密方案可行性报告（AX6 性能、CDN Range、URL 时效实测数据）。
- docs/wol.md —— 远程开机指导文档（思路/关键点/举例；入口为管理页「远程开机」卡片）。
- docs/archive/acceptance-v0.10.0.md —— v0.10.0 真机验收清单（历史文档）。
- docs/review/ —— 外部评审报告归档（按版本分目录 v0.10/v1.1/v1.2/v1.3/v1.3.1）。

## 隐私与脱敏（硬规则，PM 拍板 2026-11-22）

本仓库是公开仓库。提交内容按「范围最小化」两原则控制：

1. **外审必需的信息必须保留，但脱敏**——代码、设计/流程文档、验收清单与报告、部署脚本是评审对象，其中出现的真实值一律用占位符：
   - **网络**：内网 IP → `<router-ip>`、`<dev-host>`；代理 → `<proxy>`；
   - **路径**：本机目录与用户名 → `~/`、`<user>`（如 GOROOT/GOPATH 写 `~/go`）；
   - **云盘内容**：真实目录与文件名 → `<dir>/<file>.mkv`（实测记录加注「测试环境内容，非产品配置」）；
   - **身份与设备**：手机号（`13800000000` 这类明显伪造的测试值除外）、设备型号（产品目标设备「红米 AX6」除外）；
   - **凭据**：token / secret / key / cookie / 口令不得以明文入库。
2. **非必需的信息不推送**——真实值清单、真机日志、测试截图等留在本地 `.private/`（不入库），仓库里干脆没有。

例外（PM 拍板 2026-11-22）：部署脚本中的功能默认值（`DEV_HOST`/`DEV_USER`，私有网段、功能性配置）；docs/review/ 历史审核档案不改动（保真）。

提交前自查命令与真实值清单见 `.private/privacy-checklist.md`（本地文件，不入库；不存在则跳过）。
