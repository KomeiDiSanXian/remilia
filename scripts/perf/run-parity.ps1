param(
    [Parameter(Mandatory = $true)]
    [string]$V1Dir,
    [string]$OutDir = "perf-out",
    [string]$BenchTime = "500ms",
    [int]$Count = 3
)

$ErrorActionPreference = "Stop"

$repo = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
$v1 = (Resolve-Path $V1Dir).Path
if (-not (Test-Path (Join-Path $v1 "core\engine"))) {
    throw "V1Dir does not look like a v1 worktree: $v1"
}

$out = Join-Path $repo $OutDir
New-Item -ItemType Directory -Force -Path $out | Out-Null

$files = @(
    @{ src = "core/engine/parity_bench_test.go.txt"; dst = "core/engine/parity_bench_test.go" },
    @{ src = "core/permission/parity_bench_test.go.txt"; dst = "core/permission/parity_bench_test.go" },
    @{ src = "core/fsm/parity_bench_test.go.txt"; dst = "core/fsm/parity_bench_test.go" },
    @{ src = "command/parity_bench_test.go.txt"; dst = "command/parity_bench_test.go" },
    @{ src = "infra/kv/parity_bench_test.go.txt"; dst = "infra/kv/parity_bench_test.go" },
    @{ src = "infra/storage/parity_bench_test.go.txt"; dst = "infra/storage/parity_bench_test.go" },
    @{ src = "platform/onebot/parity_bench_test.go.txt"; dst = "platform/onebot/parity_bench_test.go" },
    @{ src = "platform/qq/parity_bench_test.go.txt"; dst = "platform/qq/parity_bench_test.go" }
)
foreach ($f in $files) {
    $src = Join-Path (Join-Path $PSScriptRoot "v1") $f.src
    $dst = Join-Path $v1 $f.dst
    New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dst) | Out-Null
    Copy-Item -Force $src $dst
}

function Invoke-Bench($dir, $pkg, $pattern, $name, $tags = @()) {
    Push-Location $dir
    try {
        $goArgs = @("test", $pkg, "-run", '^$', "-bench", $pattern, "-benchmem", "-benchtime=$BenchTime", "-count=$Count")
        if ($tags.Count -gt 0) { $goArgs = @("test") + $tags + $goArgs[1..($goArgs.Count - 1)] }
        $file = Join-Path $out $name
        Write-Host "==> $name"
        & go @goArgs 2>&1 | Tee-Object -FilePath $file
        if ($LASTEXITCODE -ne 0) { throw "benchmark failed: $name" }
    }
    finally {
        Pop-Location
    }
}

# v2：先跑，避免 v1 的进程缓存/CPU 热状态影响。
Invoke-Bench $repo "./engine" "BenchmarkParity" "v2-engine.txt"
Invoke-Bench $repo "./command" "BenchmarkParityParse" "v2-command.txt"
Invoke-Bench $repo "./builtin/permission" "BenchmarkParityAuthorize" "v2-permission.txt"
Invoke-Bench $repo "./state/filestore" "BenchmarkParityStore" "v2-filestore.txt"
Invoke-Bench $repo "./state/sqlitestore" "BenchmarkParityStore" "v2-sqlitestore.txt"
Invoke-Bench $repo "./fsm" "BenchmarkParityFSM" "v2-fsm.txt"
Invoke-Bench $repo "./transport/onebot" "BenchmarkParityOneBotDecode" "v2-onebot.txt"
Invoke-Bench $repo "./transport/qq" "BenchmarkParityQQDecode" "v2-qq.txt"
Invoke-Bench $repo "./state" "BenchmarkParityMemory" "v2-state-memory.txt"
Invoke-Bench $repo "./runtime" "BenchmarkChatRunner" "v2-runtime.txt"
Invoke-Bench $repo "./effect/fileoutbox" "BenchmarkParityEnqueue" "v2-fileoutbox.txt"

# v1：基准文件带 v1parity tag，避免影响 v1 其他测试。
Invoke-Bench $v1 "./core/engine" "BenchmarkParity" "v1-engine.txt" @("-tags", "v1parity")
Invoke-Bench $v1 "./command" "BenchmarkParityParse" "v1-command.txt" @("-tags", "v1parity")
Invoke-Bench $v1 "./core/permission" "BenchmarkParityAuthorize" "v1-permission.txt" @("-tags", "v1parity")
Invoke-Bench $v1 "./infra/kv" "BenchmarkParityStore" "v1-kv.txt" @("-tags", "v1parity")
Invoke-Bench $v1 "./infra/storage" "BenchmarkParitySQLite" "v1-sqlite.txt" @("-tags", "v1parity")
Invoke-Bench $v1 "./core/fsm" "BenchmarkParityFSM" "v1-fsm.txt" @("-tags", "v1parity")
Invoke-Bench $v1 "./platform/onebot" "BenchmarkParityOneBotDecode" "v1-onebot.txt" @("-tags", "v1parity")
Invoke-Bench $v1 "./platform/qq" "BenchmarkParityQQDecode" "v1-qq.txt" @("-tags", "v1parity")

Write-Host "done: $out"
