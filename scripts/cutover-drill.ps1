#requires -Version 7.0
<#
.SYNOPSIS
  v1 -> v2 -> v1 cutover/rollback rehearsal for a local Terminal account.

.DESCRIPTION
  This drill exercises the parts of MIG-10 that do not need a platform account:
  v1 SQLite permission/ACL import, v2 file-state startup, command handling,
  abrupt stop, restart, and rollback without mutating the v1 database.

  It deliberately uses the Terminal adapter so it is safe to run on a laptop.
  For a real OneBot/Telegram/etc. account, follow
  docs/02-user-guides/V2_CUTOVER_DRILL.md and keep v1 and v2 from consuming the
  same account at the same time.

.PARAMETER V1Db
  Path to a v1 SQLite database (data/bot.db). The drill copies it first.

.PARAMETER Account
  Account ref used for the import and the terminal v2 account: tenant/platform/account.
  Default: default/terminal/local

.PARAMETER WorkDir
  Scratch directory. Default: <temp>/remilia-cutover-drill
#>
param(
    [Parameter(Mandatory = $true)][string]$V1Db,
    [string]$Account = 'default/terminal/local',
    [string]$WorkDir = (Join-Path ([System.IO.Path]::GetTempPath()) 'remilia-cutover-drill')
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot

function Write-Step([string]$Message) {
    Write-Host "==> $Message" -ForegroundColor Cyan
}

function Assert-True([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw "drill assertion failed: $Message" }
    Write-Host "    ok: $Message" -ForegroundColor Green
}

function Invoke-TerminalPing([string]$Exe, [string]$Config, [string]$Label) {
    $psi = [System.Diagnostics.ProcessStartInfo]::new()
    $psi.FileName = $Exe
    $psi.Arguments = "--config=$Config"
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.UseShellExecute = $false
    $psi.WorkingDirectory = $WorkDir
    $p = [System.Diagnostics.Process]::Start($psi)
    try {
        Start-Sleep -Seconds 2
        if ($p.HasExited) { throw "$Label exited early: $($p.StandardError.ReadToEnd())" }
        $p.StandardInput.WriteLine('/ping')
        $p.StandardInput.Flush()
        Start-Sleep -Seconds 3
    }
    finally {
        if (-not $p.HasExited) {
            $p.Kill()
            $null = $p.WaitForExit(5000)
        }
    }
    $stdout = $p.StandardOutput.ReadToEnd()
    $stderr = $p.StandardError.ReadToEnd()
    if ($stdout -notmatch 'pong') {
        throw "$Label did not reply pong. stdout=$stdout stderr=$stderr"
    }
    Write-Host "    ok: $Label replied pong" -ForegroundColor Green
}

if (-not (Test-Path -LiteralPath $V1Db)) { throw "v1 database not found: $V1Db" }
if ($Account -notmatch '^[^/]+/[^/]+/[^/]+$') { throw "Account must be tenant/platform/account" }
$parts = $Account.Split('/')

New-Item -ItemType Directory -Force -Path $WorkDir | Out-Null
$dbCopy = Join-Path $WorkDir 'v1-copy.db'
Copy-Item -LiteralPath $V1Db -Destination $dbCopy -Force
$hashBefore = (Get-FileHash -LiteralPath $dbCopy -Algorithm SHA256).Hash
$stateDir = Join-Path $WorkDir 'state'

$remilia = Join-Path $WorkDir 'remilia.exe'
$importer = Join-Path $WorkDir 'remilia-import.exe'

Write-Step 'building v2 binaries'
Push-Location $repo
try {
    & go build -o $remilia ./cmd/remilia
    if ($LASTEXITCODE -ne 0) { throw 'go build ./cmd/remilia failed' }
    & go build -o $importer ./cmd/remilia-import
    if ($LASTEXITCODE -ne 0) { throw 'go build ./cmd/remilia-import failed' }
}
finally {
    Pop-Location
}

Write-Step 'dry-run v1 permission/ACL import'
& $importer --db $dbCopy --account $Account --state-dir $stateDir --state-backend file --dry-run
if ($LASTEXITCODE -ne 0) { throw 'importer dry-run failed' }

Write-Step 'import v1 permission/ACL into v2 file state'
& $importer --db $dbCopy --account $Account --state-dir $stateDir --state-backend file
if ($LASTEXITCODE -ne 0) { throw 'importer failed' }
Assert-True ((Get-ChildItem -LiteralPath $stateDir -Filter '*.json' -File | Measure-Object).Count -gt 0) 'v2 state was written'

Write-Step 'write drill config'
$spool = (Join-Path $WorkDir 'spool') -replace '\\', '/'
$outbox = (Join-Path $WorkDir 'outbox') -replace '\\', '/'
$state = $stateDir -replace '\\', '/'
$config = Join-Path $WorkDir 'config.yaml'
@"
version: 1
node:
  id: cutover-drill
admin:
  listen: ""
accounts:
  - tenant: $($parts[0])
    platform: $($parts[1])
    account: "$($parts[2])"
    terminal:
      chat_id: terminal
      prompt: ""
    spool_dir: $spool
    outbox_dir: $outbox
    state_dir: $state
    reply_policy: fail
state:
  backend: file
plugins:
  ping:
    enabled: true
  permission:
    enabled: true
ha:
  lease:
    backend: memory
  spool:
    backend: wal
"@ | Set-Content -LiteralPath $config -Encoding utf8

Write-Step 'start v2 and run /ping'
Invoke-TerminalPing -Exe $remilia -Config $config -Label 'first start'

Write-Step 'simulate abrupt stop and restart'
Invoke-TerminalPing -Exe $remilia -Config $config -Label 'restart'

Write-Step 'rollback checks'
$hashAfter = (Get-FileHash -LiteralPath $dbCopy -Algorithm SHA256).Hash
Assert-True ($hashBefore -eq $hashAfter) 'v1 database was not modified'
Assert-True (Test-Path -LiteralPath (Join-Path $WorkDir 'spool')) 'v2 spool directory exists'
Assert-True (Test-Path -LiteralPath (Join-Path $WorkDir 'outbox')) 'v2 outbox directory exists'

Write-Host ''
Write-Host "DRILL PASS: $Account" -ForegroundColor Green
Write-Host "evidence: $WorkDir" -ForegroundColor Green
