# AEI Framework 一键安装（Windows / PowerShell 5.1+）
#
# 做四件事：铺文件 → `aei init`（建库、建管理员、写服务定义）→ 注册开机自启
# → 启动并等健康检查通过。**健康检查不过就不报成功**。
#
# 用法（普通用户权限即可）：
#   powershell -ExecutionPolicy Bypass -File install.ps1
# 或直接双击同目录的 install.cmd。
[CmdletBinding()]
param(
  [string]$Prefix = "$env:LOCALAPPDATA\AEI",
  [string]$DataDir = "",
  [int]$Port = 8080,
  [string]$Profile = "single",
  [switch]$NoAutostart,
  [switch]$NoStart,
  [switch]$NoPath
)

$ErrorActionPreference = "Stop"
$taskName = "AEI Framework"

# 未预期的异常一律非零退出。脚本被打断却返回 0，等于告诉调用方"部署好了"，
# 而实际上一半东西没装上——用户会从错误的前提开始排障。
trap {
  Write-Host ""
  Write-Host "安装中断：$($_.Exception.Message)" -ForegroundColor Red
  Write-Host "已铺下的文件保留在 $Prefix，可重跑本脚本继续。" -ForegroundColor Yellow
  exit 1
}

function Fail($msg) {
  Write-Host ""
  Write-Host "安装失败：$msg" -ForegroundColor Red
  exit 1
}

$SelfDir = Split-Path -Parent $MyInvocation.MyCommand.Path
if (-not $DataDir) { $DataDir = Join-Path $Prefix "var\lib\aei" }

# ---- 包完整性：迁移脚本缺了就不是「装不上」，而是「装个空库还报成功」 ----
# 两个方言都查：同一个包既可能跑 SQLite 也可能配
# AEI_PG_DSN 切 PostgreSQL；只带 sqlite 那份，装完切 PG 的机器要到
# aei init / upgrade 那一步才炸。
$srcBin = Join-Path $SelfDir "bin\aei.exe"
if (-not (Test-Path $srcBin)) { Fail "安装包不完整：找不到 bin\aei.exe（当前目录 $SelfDir）" }
foreach ($d in @("sqlite", "postgres")) {
  $p = Join-Path $SelfDir "migrations\$d"
  if (-not (Test-Path $p)) { Fail "安装包不完整：找不到 migrations\$d（当前目录 $SelfDir）" }
}
# 投放清单跟包走：seed\ 里是标准规则集与工具的清单，
# 装好后 `aei seed --dir` 要读它。
if (-not (Test-Path (Join-Path $SelfDir "seed"))) { Fail "安装包不完整：找不到 seed（当前目录 $SelfDir）" }

Write-Host "==> 铺文件：$Prefix"
New-Item -ItemType Directory -Force -Path (Join-Path $Prefix "bin") | Out-Null
New-Item -ItemType Directory -Force -Path (Join-Path $Prefix "migrations") | Out-Null
Copy-Item -Force $srcBin (Join-Path $Prefix "bin\aei.exe")
# 逐文件覆盖，**不先删目录**：重装是本脚本的常规用法，而"删掉旧目录再拷"
# 会在目录被占用（正在运行的服务、杀毒扫描、资源管理器）时直接失败，
# 于是重装这件事变成"必须先手动删目录"。
# 铺两个方言：postgres 那份只有几十 KB，省掉它的
# 代价是"装完切 PG 必失败"。
foreach ($d in @("sqlite", "postgres")) {
  $src = Join-Path $SelfDir "migrations\$d"
  $dst = Join-Path $Prefix "migrations\$d"
  New-Item -ItemType Directory -Force -Path $dst | Out-Null
  Get-ChildItem -File $src | ForEach-Object {
    Copy-Item -Force $_.FullName (Join-Path $dst $_.Name)
  }
}
# 投放清单同样铺到安装目录，供 `aei seed --dir` 读取。
$seedDst = Join-Path $Prefix "seed"
New-Item -ItemType Directory -Force -Path $seedDst | Out-Null
Get-ChildItem -File (Join-Path $SelfDir "seed") -Filter *.json | ForEach-Object {
  Copy-Item -Force $_.FullName (Join-Path $seedDst $_.Name)
}

$exe = Join-Path $Prefix "bin\aei.exe"

# ---- 用户 PATH：只改用户级，不碰系统级（后者需要管理员） ----
if ($NoPath) {
  Write-Host "    按 -NoPath 跳过 PATH 注册（当前会话仍可用）"
  $env:Path = "$env:Path;$(Join-Path $Prefix 'bin')"
}
else {
$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
if (-not $userPath) { $userPath = "" }
$binDir = Join-Path $Prefix "bin"
$parts = $userPath -split ";" | Where-Object { $_ -ne "" }
if (-not ($parts | Where-Object { $_.TrimEnd("\") -ieq $binDir.TrimEnd("\") })) {
  $newPath = (@($parts) + $binDir) -join ";"
  [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
  Write-Host "    已加入用户 PATH：$binDir（新开终端生效）"
}
$env:Path = "$env:Path;$binDir"
}

# ---- 初始化 ----
Write-Host "==> 初始化：$DataDir（端口 $Port，形态 $Profile）"
& $exe init --noninteractive --data-dir $DataDir --port $Port --mode $Profile
$initCode = $LASTEXITCODE
if ($initCode -ne 0) {
  if (Test-Path (Join-Path $DataDir "config\aei.yaml")) {
    # 重跑安装脚本是正常操作；此时不重置口令，只继续装载。
    Write-Host "    检测到已安装（aei.yaml 存在），跳过初始化"
  }
  else {
    Fail "aei init 退出码 $initCode，已停止。安装目录保留在 $Prefix 供排查。"
  }
}

# ---- 开机自启：登录时启动（不需要管理员；开机启动需管理员，交给运维改 ----
$taskOK = $false
if (-not $NoAutostart) {
  $tr = "`"$exe`" serve --data-dir `"$DataDir`""
  # schtasks 可能被安全策略禁用（企业环境常见），也可能不存在。
  # 这种情况下"没有开机自启"是事实，但**不能**因此中断安装：
  # 文件与数据已就位，服务本次仍可启动。
  $taskOK = $false
  try {
    & schtasks /create /tn $taskName /tr $tr /sc onlogon /f | Out-Null
    $taskOK = ($LASTEXITCODE -eq 0)
  }
  catch {
    $taskOK = $false
  }
  if ($taskOK) {
    Write-Host "==> 开机自启：计划任务「$taskName」（登录时启动）"
  }
  else {
    Write-Host "    警告：开机自启未能注册（schtasks 不可用或被策略禁用）；文件与数据已就位" -ForegroundColor Yellow
    Write-Host "          手动配置：schtasks /create /tn `"$taskName`" /tr `"$tr`" /sc onlogon" -ForegroundColor Yellow
    # 降级必须可观测：只写控制台的话，无人值守安装跑完之后，
    # "没有开机自启"这个事实随日志一起消失。落到文件里，事后排查
    # 才能从数据目录找回——与 config 下 SERVICE-HINT.txt 同一思路。
    try {
      $failMark = Join-Path $DataDir "config\AUTOSTART-FAILED.txt"
      $failDir = Split-Path $failMark -Parent
      if (-not (Test-Path $failDir)) { New-Item -ItemType Directory -Path $failDir -Force | Out-Null }
      "开机自启未能注册（$([DateTime]::Now.ToString('s'))）：schtasks 不可用或被策略禁用。`r`n手动配置：schtasks /create /tn `"$taskName`" /tr `"$tr`" /sc onlogon" | Out-File -FilePath $failMark -Encoding utf8
    }
    catch {
      Write-Host "    （无法写出 AUTOSTART-FAILED.txt 标记）" -ForegroundColor Yellow
    }
  }
}

if ($NoStart) {
  Write-Host "==> 已按 -NoStart 部署，未启动。手动启动：`"$exe`" serve --data-dir `"$DataDir`""
  exit 0
}

# ---- 启动并等健康检查 ----
$health = "http://127.0.0.1:$Port/api/health"
$already = $false
try {
  $r = Invoke-WebRequest -UseBasicParsing -Uri $health -TimeoutSec 2
  if ($r.StatusCode -eq 200) { $already = $true }
}
catch { $already = $false }

if (-not $already) {
  if (-not $NoAutostart -and $taskOK) {
    # **由任务计划持有进程**，不是 Start-Process。
    #
    # Start-Process 起出来的进程挂在安装会话下面：安装窗口一关、或者会话被
    # 结束，服务跟着走。而"部署完成"的含义是"装完它就在跑，关掉窗口也还在跑"。
    # 用任务计划启动，"现在启动"和"登录时启动"是同一个机制，也就不会出现
    # "手动起得来、开机起不来"这种两套路径的分叉。
    Write-Host "==> 启动服务（计划任务「$taskName」）"
    try {
      & schtasks /run /tn $taskName | Out-Null
    }
    catch { }
    if ($LASTEXITCODE -ne 0) {
      Write-Host "    警告：计划任务启动失败（退出码 $LASTEXITCODE），改用直接启动" -ForegroundColor Yellow
      Start-Process -FilePath $exe -ArgumentList @("serve", "--data-dir", $DataDir) -WindowStyle Hidden | Out-Null
    }
  }
  else {
    Write-Host "==> 启动服务：$exe serve --data-dir `"$DataDir`""
    Start-Process -FilePath $exe -ArgumentList @("serve", "--data-dir", $DataDir) -WindowStyle Hidden | Out-Null
  }
}

Write-Host "==> 健康检查：$health"
$ok = $false
for ($i = 0; $i -lt 20; $i++) {
  try {
    $r = Invoke-WebRequest -UseBasicParsing -Uri $health -TimeoutSec 3
    if ($r.StatusCode -eq 200) { $ok = $true; break }
  }
  catch { }
  Start-Sleep -Seconds 2
}

if (-not $ok) {
  Write-Host ""
  Write-Host "服务已启动但健康检查未通过。" -ForegroundColor Red
  Write-Host "排查：`"$exe`" doctor --data-dir `"$DataDir`"" -ForegroundColor Yellow
  Write-Host "日志：$DataDir\logs" -ForegroundColor Yellow
  exit 1
}

Write-Host ""
Write-Host "部署完成。" -ForegroundColor Green
Write-Host "  安装目录：$Prefix"
Write-Host "  数据目录：$DataDir"
Write-Host "  健康检查：$health"
Write-Host "  自检：    `"$exe`" doctor --data-dir `"$DataDir`""
Write-Host "  卸载：    `"$exe`" uninstall --data-dir `"$DataDir`""
exit 0
