#!/bin/bash
# mini-cloud 部署准备（开发机侧，v0.10.0）
#
# 职责：交叉编译 ARM64 静态二进制（-ldflags="-s -w" 去除符号表等），把产物
#       放入暂存目录，供路由器通过 scripts/deploy-router.sh 主动拉取。
#
# 弃用 UPX（PM 拍板 2026-12-13）：AX6 的 /data 分区是 UBIFS 实时压缩文件系统，
# UPX 压缩后的数据文件系统无法再压缩（占满文件自身大小），不压缩反而实际占用
# 只多约 1M，且省去加载解压开销、消除兼容风险。文件名保持 mini-cloud-arm64-upx
# 不变（2026-11-27 拍板不改名，避免设备侧脚本改动）。
#
# 部署方向（铁律 5 / docs/process.md）：路由器作为 SSH 客户端主动连接开发机拉取；
# 开发机不作为客户端登录路由器。本脚本不含任何凭证。
#
# 用法：./scripts/deploy-prepare.sh
# 可覆盖变量：STAGING_DIR（暂存目录，默认 ~/mini-cloud-staging）、
#             UPX（upx 路径，默认 ~/upx-5.2.1-amd64_linux/upx）
set -euo pipefail

cd "$(dirname "$0")/.."

# 开发环境（env.sh 不入库，按本机实际路径配置，模板见 env.example.sh）
if [ -f ./env.sh ]; then
    # shellcheck disable=SC1091
    source ./env.sh
fi

STAGING_DIR="${STAGING_DIR:-$HOME/mini-cloud-staging}"

# 独立临时目录（P13：并发运行互不覆盖）
BUILD_DIR=$(mktemp -d)
trap 'rm -rf "$BUILD_DIR"' EXIT

echo "==> 交叉编译（ARM64 静态，-s -w 去符号；不用 UPX，见文件头说明）"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o "$BUILD_DIR/mini-cloud-arm64-upx" .

echo "==> 放入暂存目录: $STAGING_DIR"
mkdir -p "$STAGING_DIR"
cp "$BUILD_DIR/mini-cloud-arm64-upx" "$STAGING_DIR/mini-cloud-arm64-upx"

# 加密工具 Windows 版（铁律 5 跨平台：PM 在 Windows 上传云盘文件，发版必交付）
echo "==> 编译加密工具 Windows 版（mcrypt.exe）"
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o "$STAGING_DIR/mcrypt.exe" ./cmd/mcrypt/

SIZE=$(stat -c%s "$STAGING_DIR/mini-cloud-arm64-upx")
echo "==> 完成：$STAGING_DIR/mini-cloud-arm64-upx"
echo "==> 文件体积（铁律 10 观察项；AX6 /data 为 UBIFS 实时压缩，实际占用小于文件大小）: $SIZE 字节"
