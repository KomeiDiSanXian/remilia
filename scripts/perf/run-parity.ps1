param(
    [string]$V1Ref = "v1-archived",
    [string]$OutDir = "perf-out",
    [string]$BenchTime = "300ms",
    [int]$Count = 3,
    [string]$Subset = "",
    [string]$TmpRoot = "",
    [switch]$ListWorkloads,
    [string]$V1Dir = ""
)

$ErrorActionPreference = "Stop"

if ($V1Dir -ne "") {
    throw "-V1Dir is no longer used: run-parity.ps1 creates and cleans a temporary detached worktree from -V1Ref ($V1Ref); pass -V1Ref to select a pinned v1 commit/branch."
}

$nodeScript = Join-Path $PSScriptRoot "run-parity.mjs"
$nodeArgs = @($nodeScript, "--v1-ref", $V1Ref, "--out-dir", $OutDir, "--benchtime", $BenchTime, "--count", "$Count")
if ($Subset -ne "") { $nodeArgs += @("--subset", $Subset) }
if ($TmpRoot -ne "") { $nodeArgs += @("--tmp-root", $TmpRoot) }
if ($ListWorkloads) { $nodeArgs += "--list-workloads" }

& node @nodeArgs
exit $LASTEXITCODE
