# 快传收件箱 fpk 构建脚本（Windows PowerShell 5+）
# 用法：
#   .\build.ps1                 # 交叉编译 linux/amd64 并用 fnpack 打包
#   .\build.ps1 -SkipVerify     # 跳过结构校验
# 依赖：Go 1.21+（PATH 中）、fnpack（PATH 中，或放在 _dl\fnpack.exe，或设置 $env:FNPACK）
param(
    [switch]$SkipVerify
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
$src = Join-Path $root "src"
$binDir = Join-Path $root "fpk-src\app\bin"
New-Item -ItemType Directory -Force -Path $binDir | Out-Null

Write-Host "==> 交叉编译 linux/amd64 ..." -ForegroundColor Cyan
$env:CGO_ENABLED = "0"
$env:GOOS = "linux"
$env:GOARCH = "amd64"
go build -trimpath -ldflags "-s -w" -o (Join-Path $binDir "fn-upload") $src
if ($LASTEXITCODE -ne 0) { throw "Go 编译失败" }

$fnpack = $env:FNPACK
if (-not $fnpack -and (Get-Command fnpack -ErrorAction SilentlyContinue)) { $fnpack = "fnpack" }
if (-not $fnpack) {
    $local = Join-Path $root "_dl\fnpack.exe"
    if (Test-Path $local) { $fnpack = $local }
}
if (-not $fnpack) {
    throw "未找到 fnpack：请将其加入 PATH、放到 _dl\fnpack.exe，或设置环境变量 FNPACK"
}

Write-Host "==> fnpack 打包 ..." -ForegroundColor Cyan
Push-Location $root
try {
    & $fnpack build -d (Join-Path $root "fpk-src")
    if ($LASTEXITCODE -ne 0) { throw "fnpack 打包失败" }
} finally {
    Pop-Location
}

if (-not $SkipVerify) {
    $verifier = Join-Path $root "scripts\verify_fpk.py"
    if (Test-Path $verifier) {
        Write-Host "==> 校验 fpk 结构 ..." -ForegroundColor Cyan
        $env:FPK_SRC = Join-Path $root "fpk-src"
        $env:FPK_BIN_PATTERN = "fn-upload"
        python $verifier
        if ($LASTEXITCODE -ne 0) { throw "fpk 校验失败" }
    }
}

Write-Host "完成：$(Join-Path $root 'cn.upload.inbox.fpk')" -ForegroundColor Green
