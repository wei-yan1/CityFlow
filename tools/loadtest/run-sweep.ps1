# 自动阶梯加压：按倍率逐级放大写链路强度，找出「意外错误率 <= MaxErrorRate」的最大档位。
# 每级调用 run-write.ps1 跑完整套场景；只要任一场景越线，就停在该级，上一级即为上限。
# 用法：
#   powershell -ExecutionPolicy Bypass -File .\run-sweep.ps1                       # 1x / 2x / 3x 三档
#   powershell -NoProfile -ExecutionPolicy Bypass -File .\run-sweep.ps1 -Levels "1,1.5,2,2.5,3" # 自定义倍率
param(
    [string]$BaseUrl = 'http://127.0.0.1:18088',
    [int]$DurationSeconds = 10,
    [string[]]$Levels = @('1', '1.5', '2', '2.5', '3'),
    [int]$PayVUs = 50,
    [int]$LikeVUs = 30,
    [int]$LocRiders = 100,
    [int]$ClaimVUs = 40,
    [int]$CouponPayVUs = 30,
    [int]$ReleaseVUs = 4,
    [int]$RaceCouponStock = 30,
    [int]$RaceCouponAttempts = 200,
    [int]$RaceTasks = 20,
    [int]$RaceAttempts = 200,
    [double]$MaxErrorRate = 0.001,
    [string[]]$Scenarios = @('payment', 'lifecycle', 'race', 'likes', 'location', 'coupon', 'couponpay'),
    [switch]$SkipStartStack
)

$ErrorActionPreference = 'Stop'
if ($Scenarios.Count -eq 1 -and $Scenarios[0] -match ',') {
    $Scenarios = @($Scenarios[0] -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ })
}
if ($Levels.Count -eq 1 -and $Levels[0] -match ',') {
    $Levels = @($Levels[0] -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ })
}
if ($Levels.Count -eq 0) { throw '至少要提供一个加压档位。' }
$invalidLevels = @($Levels | Where-Object { $_ -notmatch '^\d+(?:\.\d+)?$' -or [double]$_ -le 0 })
if ($invalidLevels.Count -gt 0) { throw "档位必须是大于 0 的数字，收到：$($invalidLevels -join ', ')" }
$levelNumbers = @($Levels | ForEach-Object { [double]$_ })
for ($i = 1; $i -lt $levelNumbers.Count; $i++) {
    if ($levelNumbers[$i] -le $levelNumbers[$i - 1]) { throw '档位必须严格递增，避免较低倍率覆盖较高倍率的结论。' }
}
if ($ClaimVUs -gt 0 -and ($ClaimVUs * $levelNumbers[-1]) -gt 400) {
    throw "最高档会把 ClaimVUs 放大到 $([int][math]::Round($ClaimVUs * $levelNumbers[-1]))，超过 run-write.ps1 的 400 上限。请降低最高倍率或基础 ClaimVUs。"
}

$Root = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$Runner = Join-Path $PSScriptRoot 'run-write.ps1'
if (-not (Test-Path -LiteralPath $Runner)) { throw "找不到 run-write.ps1：$Runner" }

$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$sweepDir = Join-Path $Root "docs\qa\perf\sweep-$stamp"
New-Item -ItemType Directory -Force -Path $sweepDir | Out-Null
Start-Transcript -Path (Join-Path $sweepDir 'console.txt') -Force | Out-Null

function Get-WriteRunDirs {
    @(Get-ChildItem -Path (Join-Path $Root 'docs\qa\perf') -Directory -Filter 'write-*' -ErrorAction SilentlyContinue |
        Sort-Object Name | ForEach-Object { $_.FullName })
}
function Test-Port {
    param([int]$Port)
    return [bool](Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue)
}
function Get-PortPid {
    param([int]$Port)
    $conn = Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($conn) { return [int]$conn.OwningProcess }
    return 0
}

$baseUri = [Uri]$BaseUrl
if ($baseUri.Host -notin @('127.0.0.1', 'localhost')) { throw 'run-sweep 只支持本机 BaseUrl。' }
$benchPort = $baseUri.Port
$gatewayWasRunning = Test-Port $benchPort
if ($gatewayWasRunning) {
    $requestedPort = $benchPort
    $gatewayWasRunning = $false
    $selectedPort = 0
    for ($candidate = $requestedPort + 1; $candidate -le [math]::Min(65535, $requestedPort + 20); $candidate++) {
        if (-not (Test-Port $candidate)) { $selectedPort = $candidate; break }
    }
    if ($selectedPort -eq 0) { throw "压测端口 $requestedPort 已被占用，且后续 20 个端口都不可用。" }
    $builder = [System.UriBuilder]::new($baseUri)
    $builder.Port = $selectedPort
    $BaseUrl = $builder.Uri.AbsoluteUri.TrimEnd('/')
    $benchPort = $selectedPort
    Write-Host "端口 $requestedPort 已占用；本轮使用独立 Benchmark Gateway：$BaseUrl" -ForegroundColor Yellow
}
$results = @()
$stopReason = ''
$errPct = ('{0:P2}' -f $MaxErrorRate)
$checkPct = ('{0:P2}' -f (1 - $MaxErrorRate))

Write-Host ''
Write-Host 'CityFlow 写链路阶梯加压' -ForegroundColor Cyan
Write-Host "档位：$($Levels -join ', ')"
Write-Host "单档 ${DurationSeconds}s；判据：意外错误率 <= $errPct 且检查通过率 >= $checkPct"
Write-Host "汇总结论目录：$sweepDir"
Write-Host ''

try {
    foreach ($level in $Levels) {
        $f = [double]$level
        $p = @{
            BaseUrl       = $BaseUrl
            DurationSeconds = $DurationSeconds
            PayVUs        = [int][math]::Round($PayVUs * $f)
            LifeVUs       = 20   # 骑手 max_concurrent_tasks 硬上限
            LikeVUs       = [int][math]::Round($LikeVUs * $f)
            LocRiders     = [int][math]::Round($LocRiders * $f)
            RaceTasks     = $RaceTasks
            RaceAttempts  = $RaceAttempts
            ClaimVUs      = [int][math]::Round($ClaimVUs * $f)
            CouponPayVUs  = [int][math]::Round($CouponPayVUs * $f)
            ReleaseVUs    = [math]::Max(4, [int][math]::Round($ReleaseVUs * $f))
            # 库存固定不放缩：抢领要断言「成功数恰好等于库存」，库存必须落在账号池内。
            RaceCouponStock = $RaceCouponStock
            RaceCouponAttempts = [math]::Max($RaceCouponAttempts, $RaceCouponStock * 4)
            Scenarios     = $Scenarios
        }
        if ($SkipStartStack) { $p.SkipStartStack = $true }
        Write-Host ''
        Write-Host "===== 档位 ${level}x（pay=$($p.PayVUs) like=$($p.LikeVUs) riders=$($p.LocRiders) claim=$($p.ClaimVUs) couponpay=$($p.CouponPayVUs)）=====" -ForegroundColor Yellow

        $before = Get-WriteRunDirs
        $runDir = ''
        try {
            & $Runner @p
            $after = Get-WriteRunDirs
            $runDir = @($after | Where-Object { $before -notcontains $_ }) | Select-Object -Last 1
        } catch {
            $stopReason = "档位 ${level}x 执行失败：$($_.Exception.Message)"
            Write-Host $stopReason -ForegroundColor Red
            break
        }
        if (-not $runDir) {
            $stopReason = "档位 ${level}x 没有生成本轮结果目录，视为未完成。"
            Write-Host $stopReason -ForegroundColor Red
            break
        }

        $csv = Join-Path $runDir 'results.csv'
        if (-not (Test-Path -LiteralPath $csv)) {
            $stopReason = "档位 ${level}x 没有 results.csv，视为未完成。"
            Write-Host $stopReason -ForegroundColor Red
            break
        }
        $rows = @(Import-Csv -LiteralPath $csv)
        $missingScenarios = @($Scenarios | Where-Object { $_ -notin @($rows | ForEach-Object { $_.scenario }) })
        if ($missingScenarios.Count -gt 0) {
            $stopReason = "档位 ${level}x 结果不完整，缺少场景：$($missingScenarios -join ', ')。"
            Write-Host $stopReason -ForegroundColor Red
            break
        }
        $worstErr = 0.0
        $minCheck = 1.0
        $txTotal = 0.0
        foreach ($r in $rows) {
            $e = [double]$r.unexpected_error_rate
            $c = [double]$r.check_rate
            if ($e -gt $worstErr) { $worstErr = $e }
            if ($c -lt $minCheck) { $minCheck = $c }
            $txTotal += [double]$r.tx_per_s
        }
        $correctnessPassed = @($rows | Where-Object { $_.correctness_pass -eq 'False' }).Count -eq 0
        $passed = ($worstErr -le $MaxErrorRate) -and ($minCheck -ge (1 - $MaxErrorRate)) -and $correctnessPassed -and ($rows.Count -gt 0)

        $results += [pscustomobject]@{
            level            = "${level}x"
            pay_vus          = $p.PayVUs
            like_vus         = $p.LikeVUs
            loc_riders       = $p.LocRiders
            claim_vus        = $p.ClaimVUs
            couponpay_vus    = $p.CouponPayVUs
            worst_error_rate = [math]::Round($worstErr, 5)
            min_check_rate   = [math]::Round($minCheck, 5)
            correctness_pass = $correctnessPassed
            sum_tx_per_s     = [math]::Round($txTotal, 1)
            verdict          = $(if ($passed) { '通过' } else { '越线' })
            run_dir          = $runDir
        }

        Write-Host ("档位 {0}x：最差意外错误率 {1:P2}；最低检查通过率 {2:P2}；各场景 TPS 合计 {3:N1} → {4}" -f `
            $level, $worstErr, $minCheck, $txTotal, $(if ($passed) { '通过' } else { '越线' })) `
            -ForegroundColor $(if ($passed) { 'Green' } else { 'Red' })

        if (-not $passed) {
            $stopReason = "档位 ${level}x 越过 $errPct 错误率门槛，停止加压。"
            break
        }
    }
}
finally {
    if ($results.Count -gt 0) {
        $results | Export-Csv -LiteralPath (Join-Path $sweepDir 'sweep-results.csv') -NoTypeInformation -Encoding utf8
    }

    $passedLevels = @($results | Where-Object { $_.verdict -eq '通过' })
    $lines = New-Object System.Collections.Generic.List[string]
    $lines.Add('# CityFlow 写链路阶梯加压结论')
    $lines.Add('')
    $lines.Add("- 时间：$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss')")
    $lines.Add("- 地址：$BaseUrl；单档 ${DurationSeconds}s；判据：意外错误率 <= $errPct")
    $lines.Add('- 支付渠道 MOCK（AllowMockPay 仅 dev/test 开启）；全部为本机单机数据，客户端与服务同机。')
    $lines.Add('')
    $lines.Add('## 档位结果')
    $lines.Add('')
    $lines.Add('| 档位 | 支付 VU | 点赞 VU | 骑手 | 领券 VU | 带券支付 VU | 最差意外错误率 | 最低检查通过率 | 正确性断言 | 各场景 TPS 合计 | 结论 |')
    $lines.Add('|---|---:|---:|---:|---:|---:|---:|---:|---|---:|---|')
    foreach ($r in $results) {
        $lines.Add(("| {0} | {1} | {2} | {3} | {4} | {5} | {6:P2} | {7:P2} | {8:N1} | {9} |" -f `
            $r.level, $r.pay_vus, $r.like_vus, $r.loc_riders, $r.claim_vus, $r.couponpay_vus,
            $r.worst_error_rate, $r.min_check_rate, $(if ($r.correctness_pass) { '通过' } else { '失败' }), $r.sum_tx_per_s, $r.verdict))
    }
    $lines.Add('')
    $lines.Add('## 结论')
    $lines.Add('')
    if ($passedLevels.Count -gt 0) {
        $top = $passedLevels | Select-Object -Last 1
        $lines.Add("在单机、错误率 <= $errPct 的约束下，最大通过档位为 **$($top.level)**（支付 $($top.pay_vus) VU / 点赞 $($top.like_vus) VU / 骑手 $($top.loc_riders) / 领券 $($top.claim_vus) VU / 带券支付 $($top.couponpay_vus) VU）。")
        $lines.Add('')
        $lines.Add("该档位明细见根目录下的 write-* 结果目录：$($top.run_dir)")
    } else {
        $lines.Add('没有任何档位通过判据，说明第一档已越过 0.1% 错误率门槛，需要回退到更低强度或先排查错误来源。')
    }
    if ($stopReason) { $lines.Add(''); $lines.Add("停止原因：$stopReason") }
    $lines.Add('')
    $lines.Add('## 每档明细')
    $lines.Add('')
    foreach ($r in $results) { $lines.Add("- $($r.level)：$($r.run_dir)") }
    $lines.Add('')
    $lines.Add('## 读法')
    $lines.Add('')
    $lines.Add('- 各场景 TPS 合计会把 pay/lifecycle/likes/location/coupon/couponpay 这些不同口径的 TPS 相加，只用于粗略看量级，不等于系统总吞吐。')
    $lines.Add('- 越线的第一个档位通常先暴露在某一条具体链路上，看该档位 results.csv 的意外错误率列即可定位。')
    $lines.Add('- 提升强度靠加 VU（客户端并发）与加骑手（位置上报容量），不是加单骑手频率（服务端 10s 硬限频）。')
    $lines.Add('- 券场景每个 VU 独占一个账号；账号池不够时 runner 会自动多建骑手账号。')
    $lines.Add('')
    Set-Content -LiteralPath (Join-Path $sweepDir 'sweep-summary.md') -Value ($lines -join "`r`n") -Encoding utf8

    if (-not $gatewayWasRunning) {
        $gwPid = Get-PortPid $benchPort
        if ($gwPid -gt 0) { try { Stop-Process -Id $gwPid -Force -ErrorAction Stop; Write-Host '已停止阶梯加压期间启动的 Benchmark Gateway。' } catch { } }
    }
    Stop-Transcript | Out-Null
}

Write-Host ''
Write-Host "完成。结论：$(Join-Path $sweepDir 'sweep-summary.md')" -ForegroundColor Green
if ($stopReason) { Write-Host $stopReason -ForegroundColor Yellow }
if ($stopReason -match '执行失败|没有生成|没有 results.csv|结果不完整') { exit 1 }
if ($results.Count -gt 0 -and @($results | Where-Object { $_.verdict -eq '通过' }).Count -eq 0) { exit 2 }
