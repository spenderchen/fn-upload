#!/usr/bin/env bash
# 快传收件箱 fpk 构建脚本（Linux / macOS）
# 用法：./build.sh [--skip-verify]
# 依赖：Go 1.21+、fnpack（PATH 中，或通过 FNPACK 环境变量指定）
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SKIP_VERIFY=0
[ "${1:-}" = "--skip-verify" ] && SKIP_VERIFY=1

mkdir -p "$ROOT/fpk-src/app/bin"

echo "==> 交叉编译 linux/amd64 ..."
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w" -o "$ROOT/fpk-src/app/bin/fn-upload" "$ROOT/src"

FNPACK_BIN="${FNPACK:-}"
if [ -z "$FNPACK_BIN" ] && command -v fnpack >/dev/null 2>&1; then
    FNPACK_BIN="fnpack"
fi
if [ -z "$FNPACK_BIN" ]; then
    echo "未找到 fnpack：请将其加入 PATH，或设置 FNPACK=/path/to/fnpack" >&2
    exit 1
fi

echo "==> fnpack 打包 ..."
cd "$ROOT"
"$FNPACK_BIN" build -d "$ROOT/fpk-src"

if [ "$SKIP_VERIFY" -eq 0 ] && [ -f "$ROOT/scripts/verify_fpk.py" ]; then
    echo "==> 校验 fpk 结构 ..."
    FPK_SRC="$ROOT/fpk-src" FPK_BIN_PATTERN=fn-upload python3 "$ROOT/scripts/verify_fpk.py"
fi

echo "完成：$ROOT/cn.upload.inbox.fpk"
