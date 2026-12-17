param(
    [string]$BaseUrl = 'http://127.0.0.1:18088',
    [int]$DurationSeconds = 10,
    [int]$PayVUs = 50,
    [int]$LifeVUs = 20,
    [int]$LikeVUs = 30,
    [int]$LocRiders = 100,
    [int]$RaceTasks = 20,
    [int]$RaceAttempts = 200,
    [int]$RaceVUs = 20,
    [int]$ClaimVUs = 40,
    [int]$CouponPayVUs = 30,
    [int]$ReleaseVUs = 4,
    [int]$RaceCouponStock = 30,
    [int]$RaceCouponAttempts = 200,
    [int]$UserCount = 8,
    [switch]$CapacityMode,
    [string[]]$Rates = @('1', '2', '4', '8', '16', '32', '64'),
    [string[]]$LocationLevels = @('100', '200', '300', '400', '500', '600'),
    [string[]]$Flows = @('payment', 'lifecycle', 'coupon', 'couponpay', 'coupon_release', 'likes'),
    [int]$MaxVUs = 400,
    [switch]$PlanOnly,
    [string]$Password = 'cityflow123',
    [string[]]$Scenarios = @('payment', 'lifecycle', 'race', 'likes', 'location', 'coupon', 'couponpay'),
    [switch]$SkipStartStack,
    [switch]$KeepGateway,
    [switch]$SkipCleanup
)

$ErrorActionPreference = 'Stop'
# pwsh -File 会把 "a,b" 整体当作一个字符串传进来，这里展开成真正的数组，
# 否则 -contains 全部落空、场景被静默跳过。
if ($Scenarios.Count -eq 1 -and $Scenarios[0] -match ',') {
    $Scenarios = @($Scenarios[0] -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ })
}
if ($Flows.Count -eq 1 -and $Flows[0] -match ',') {
    $Flows = @($Flows[0] -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ })
}
if ($CapacityMode) {
    if ($Rates.Count -eq 1 -and $Rates[0] -match ',') { $Rates = @($Rates[0] -split ',' | ForEach-Object { $_.Trim() }) }
    if ($LocationLevels.Count -eq 1 -and $LocationLevels[0] -match ',') { $LocationLevels = @($LocationLevels[0] -split ',' | ForEach-Object { $_.Trim() }) }
    $parsedRates = @()
    foreach ($rateText in $Rates) {
        if ($rateText -notmatch '^\d+$' -or [int]$rateText -lt 1) { throw "Rates 必须是正整数目标 TPS：$rateText" }
        $parsedRates += [int]$rateText
    }
    $parsedLocationLevels = @()
    foreach ($levelText in $LocationLevels) {
        if ($levelText -notmatch '^\d+$' -or [int]$levelText -lt 1) { throw "LocationLevels 必须是正整数：$levelText" }
        $parsedLocationLevels += [int]$levelText
    }
    $Rates = [int[]]$parsedRates
    $LocationLevels = [int[]]$parsedLocationLevels
    if ($DurationSeconds -ne 10) { throw 'CapacityMode 单档固定 10 秒，以覆盖完整位置限频窗口并保持档间可比。' }
    if ($Rates.Count -eq 0 -or @($Rates | Where-Object { $_ -lt 1 }).Count -gt 0) { throw 'Rates 必须是正整数目标 TPS。' }
    for ($i = 1; $i -lt $Rates.Count; $i++) {
        $currentRate = [int]$Rates[$i]
        $previousRate = [int]$Rates[$i - 1]
        if ($currentRate -le $previousRate) {
            throw "Rates 必须严格递增：$previousRate 后面出现了 $currentRate。"
        }
    }
    if ($LocationLevels.Count -eq 0 -or @($LocationLevels | Where-Object { $_ -lt 1 }).Count -gt 0) { throw 'LocationLevels 必须是正整数骑手数。' }
    for ($i = 1; $i -lt $LocationLevels.Count; $i++) { if ($LocationLevels[$i] -le $LocationLevels[$i - 1]) { throw 'LocationLevels 必须严格递增。' } }
    if ($RaceTasks -lt 1 -or $RaceAttempts -lt $RaceTasks) { throw 'RaceAttempts 必须不少于正数 RaceTasks。' }
    if ($RaceCouponStock -lt 1 -or $RaceCouponAttempts -lt $RaceCouponStock) { throw 'RaceCouponAttempts 必须不少于正数 RaceCouponStock。' }
    $validFlows = @('payment', 'lifecycle', 'coupon', 'couponpay', 'coupon_release', 'likes')
    $invalidFlows = @($Flows | Where-Object { $_ -notin $validFlows })
    if ($Flows.Count -eq 0 -or $invalidFlows.Count -gt 0) { throw "Flows 只允许：$($validFlows -join ', ')" }
    if ($MaxVUs -lt 4 -or $MaxVUs -gt 1000) { throw 'MaxVUs 必须在 4 到 1000 之间。' }
    $maxTransactions = [int]([int]$Rates[-1] * $DurationSeconds)
    $UserCount = [math]::Max($UserCount, [math]::Max($maxTransactions, $RaceCouponAttempts))
    $LocRiders = [math]::Max($maxTransactions, [int]$LocationLevels[-1])
    if ($UserCount -gt 5000 -or $LocRiders -gt 5000) { throw 'CapacityMode 账号/骑手夹具上限为 5000；请降低目标速率或测试时长。' }
} else {
    $UserCount = [math]::Max($UserCount, [math]::Max($PayVUs, [math]::Max($LifeVUs, $CouponPayVUs + $ReleaseVUs)))
}
if ($CapacityMode -and $PlanOnly) {
    $poolNeeded = [math]::Max($ClaimVUs, [math]::Max($CouponPayVUs + $ReleaseVUs, $RaceCouponStock))
    $plannedRiders = [math]::Max([math]::Max($LifeVUs, $LocRiders), [math]::Max($RaceVUs, [math]::Max(1, $poolNeeded - $UserCount)))
    Write-Host "计划：rates=$($Rates -join ',') location_riders=$($LocationLevels -join ',') duration=${DurationSeconds}s max_vus=$MaxVUs"
    Write-Host "夹具：users=$UserCount riders=$plannedRiders race_coupon_attempts=$RaceCouponAttempts"
    return
}
$Root = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$K6 = Join-Path $PSScriptRoot 'bin\k6.exe'
if (-not (Test-Path -LiteralPath $K6)) { throw "找不到 k6.exe：$K6" }
if ($LifeVUs -gt 20) { throw 'LifeVUs 不能超过 20（骑手 max_concurrent_tasks 上限）。' }
if ($ClaimVUs -gt 400) { throw 'ClaimVUs 上限 400。' }
$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$runDir = Join-Path $Root "docs\qa\perf\write-$stamp"
New-Item -ItemType Directory -Force -Path $runDir | Out-Null
New-Item -ItemType Directory -Force -Path (Join-Path $runDir 'screenshots') | Out-Null
Start-Transcript -Path (Join-Path $runDir 'console.txt') -Force | Out-Null

$gatewayProc = $null
$tokenBundlePath = $null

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
function Get-Cpu {
    param([int[]]$ProcessId)
    $total = 0.0
    foreach ($id in $ProcessId) {
        if ($id -le 0) { continue }
        try { $total += (Get-Process -Id $id -ErrorAction Stop).CPU } catch { }
    }
    return $total
}
function Try-LoginToken {
    param([string]$Email)
    $body = @{ email = $Email; password = $Password } | ConvertTo-Json -Compress
    $resp = Invoke-WebRequest -UseBasicParsing -SkipHttpErrorCheck -Uri "$BaseUrl/api/v1/auth/login" `
        -Method Post -ContentType 'application/json' -Body $body -TimeoutSec 15
    if ([int]$resp.StatusCode -in @(401, 404)) { return $null }
    if ([int]$resp.StatusCode -ne 200) { throw "登录失败：$Email (HTTP $($resp.StatusCode))" }
    $resp = $resp.Content | ConvertFrom-Json
    if (-not $resp.access_token) { throw "登录失败：$Email" }
    return [string]$resp.access_token
}
function Login-Token {
    param([string]$Email)
    $token = Try-LoginToken $Email
    if (-not $token) { throw "账号不存在或凭据无效：$Email" }
    return $token
}
function Get-HttpStatus {
    param($ErrorRecord)
    try { return [int]$ErrorRecord.Exception.Response.StatusCode.value__ } catch { return 0 }
}
function Invoke-Api {
    param([string]$Method, [string]$Path, $Token, $Body)
    $headers = @{}
    if ($Token) { $headers.Authorization = "Bearer $Token" }
    $args = @{ Uri = "$BaseUrl$Path"; Method = $Method; Headers = $headers; TimeoutSec = 20 }
    if ($null -ne $Body) {
        $args.ContentType = 'application/json'
        $args.Body = ($Body | ConvertTo-Json -Depth 8 -Compress)
    }
    return Invoke-RestMethod @args
}
function Get-MetricNumber {
    param($Metric, [string]$Name)
    if ($null -eq $Metric) { return 0.0 }
    if ($Metric.values) {
        $prop = $Metric.values.PSObject.Properties | Where-Object { $_.Name -eq $Name } | Select-Object -First 1
        if ($prop) { return [double]$prop.Value }
    }
    $prop = $Metric.PSObject.Properties | Where-Object { $_.Name -eq $Name } | Select-Object -First 1
    if ($prop) { return [double]$prop.Value }
    return 0.0
}

function Get-SummaryMetric {
    param($Summary, [string]$MetricName, [string]$Field)
    if ($null -eq $Summary -or $null -eq $Summary.metrics) { return 0.0 }
    $property = $Summary.metrics.PSObject.Properties[$MetricName]
    if (-not $property) { return 0.0 }
    return (Get-MetricNumber $property.Value $Field)
}

function Restart-CapacityPaymentMock {
    $portPid = Get-PortPid 8094
    if ($portPid -le 0) { throw 'Payment RPC 8094 未监听，无法启用本地 mock 支付。' }
    $process = Get-CimInstance Win32_Process -Filter "ProcessId=$portPid"
    $expectedExe = [IO.Path]::GetFullPath((Join-Path $Root 'bin\payment.exe'))
    if (-not $process -or [IO.Path]::GetFullPath($process.ExecutablePath) -ne $expectedExe) {
        throw "拒绝重启非 CityFlow Payment 进程 PID $portPid。"
    }
    Write-Host 'Payment 明确以 mock-pay 关闭状态返回 403；重启本地测试进程启用 CITYFLOW_PAYMENT_ALLOW_MOCK_PAY=true。' -ForegroundColor Yellow
    Stop-Process -Id $portPid -Force
    $deadline = (Get-Date).AddSeconds(10)
    while ((Get-Date) -lt $deadline -and (Test-Port 8094)) { Start-Sleep -Milliseconds 200 }
    if (Test-Port 8094) { throw 'Payment 旧进程未释放 8094 端口。' }
    $env:CITYFLOW_PAYMENT_ALLOW_MOCK_PAY = 'true'
    try {
        & (Join-Path $PSScriptRoot 'start-stack.ps1') -SkipDocker
    } finally {
        Remove-Item Env:CITYFLOW_PAYMENT_ALLOW_MOCK_PAY -ErrorAction SilentlyContinue
    }
    if (-not (Test-Port 8094)) { throw '重启后的 Payment 没有监听 8094。' }
    $script:backendPids['payment'] = Get-PortPid 8094
}

function New-CapacityCoupon {
    param([string]$Label, [int]$Quantity, [int]$PerUserLimit)
    $id = [guid]::NewGuid().ToString()
    $code = 'LC' + $id.Replace('-', '').Substring(0, 18)
    $title = "LOADTEST $Label"
    $sql = @"
INSERT INTO coupons (id,code,title,type,value_fen,total_quantity,per_user_limit,status,applicable_task_types,starts_at,ends_at)
VALUES ('$id','$code','$title','AMOUNT',100,$Quantity,$PerUserLimit,'ACTIVE','[]','2026-01-01 00:00:00','2099-12-31 23:59:59');
"@
    $envFile = Join-Path $Root '.env'
    $dsnLine = Get-Content -LiteralPath $envFile | Where-Object { $_ -match '^PROMOTION_DATABASE_DSN=' } | Select-Object -First 1
    if (-not $dsnLine) { throw '.env 缺少 PROMOTION_DATABASE_DSN。' }
    $dsn = $dsnLine.Substring('PROMOTION_DATABASE_DSN='.Length).Trim().Trim('"')
    if ($dsn -notmatch '^([^:]+):([^@]*)@tcp\([^)]+\)/([^?]+)') { throw 'PROMOTION_DATABASE_DSN 格式无法解析。' }
    $dbUser = $Matches[1]; $dbPass = $Matches[2]; $dbName = $Matches[3]
    $mysqlOut = & docker exec --env "MYSQL_PWD=$dbPass" cityflow-mysql mysql "--user=$dbUser" $dbName --default-character-set=utf8mb4 -e $sql 2>&1
    if ($LASTEXITCODE -ne 0) { throw "LOADTEST 优惠券准备失败：$mysqlOut" }
    return $id
}

function Invoke-CapacityK6 {
    param([string]$Name, [string]$ScriptName, [hashtable]$Environment)
    $scriptPath = Join-Path $PSScriptRoot $ScriptName
    if (-not (Test-Path -LiteralPath $scriptPath)) { throw "找不到 k6 脚本：$scriptPath" }
    $summaryPath = Join-Path $runDir "$Name-summary.json"
    $logPath = Join-Path $runDir "$Name.log"
    $stdoutPath = Join-Path $runDir "$Name.stdout.tmp"
    $stderrPath = Join-Path $runDir "$Name.stderr.tmp"
    foreach ($entry in $Environment.GetEnumerator()) { Set-Item -Path "Env:$($entry.Key)" -Value ([string]$entry.Value) }
    $args = @('run', '--summary-export', $summaryPath, $scriptPath)
    $quoted = foreach ($arg in $args) { if ($arg -match '[\s"]') { '"' + ($arg -replace '"', '\"') + '"' } else { $arg } }
    $process = Start-Process -FilePath $K6 -ArgumentList ($quoted -join ' ') -WorkingDirectory $PSScriptRoot `
        -PassThru -Wait -NoNewWindow -RedirectStandardOutput $stdoutPath -RedirectStandardError $stderrPath
    $logParts = @()
    if (Test-Path -LiteralPath $stdoutPath) { $logParts += Get-Content -LiteralPath $stdoutPath }
    if (Test-Path -LiteralPath $stderrPath) { $logParts += Get-Content -LiteralPath $stderrPath }
    $logParts | Set-Content -LiteralPath $logPath -Encoding utf8
    Remove-Item -LiteralPath $stdoutPath, $stderrPath -Force -ErrorAction SilentlyContinue
    $summary = $null
    if (Test-Path -LiteralPath $summaryPath) { $summary = Get-Content -LiteralPath $summaryPath -Raw | ConvertFrom-Json }
    return [pscustomobject]@{ ExitCode = [int]$process.ExitCode; Summary = $summary; SummaryPath = $summaryPath; LogPath = $logPath }
}

function Invoke-CapacitySuite {
    $script:preflightRows = @()
    $script:raceRows = @()
    $script:capacityRows = @()
    $preflightFlows = @($Flows + 'location' | Select-Object -Unique)
    $script:allPreflightPassed = $true
    $roundIndex = 0
    $script:backendMap = @{
        payment = @('task', 'payment'); lifecycle = @('task', 'payment'); coupon = @('promotion')
        couponpay = @('task', 'payment', 'promotion'); coupon_release = @('task', 'payment', 'promotion')
        likes = @('discovery', 'reaction'); location = @('tracking')
    }

    function Add-FlowPreflight([string]$flow) {
        $couponId = ''
        if ($flow -in @('coupon', 'couponpay', 'coupon_release')) {
            $couponId = New-CapacityCoupon -Label "preflight-$flow-$stamp" -Quantity 1000 -PerUserLimit 1
        }
        $envMap = @{
            PHASE = 'preflight'; FLOW = $flow; ITERATIONS = 1; DURATION = "${DurationSeconds}s"
            RATE = 1; TIME_UNIT = '1s'; PREALLOCATED_VUS = 4; MAX_VUS = 4
            ROUND = "preflight-$flow"; ROUND_INDEX = 0; LT_PAY_COUPON_ID = $couponId
        }
        $run = Invoke-CapacityK6 -Name "preflight-$flow" -ScriptName 'write-capacity.js' -Environment $envMap
        $started = Get-SummaryMetric $run.Summary 'txn_started' 'count'
        $success = Get-SummaryMetric $run.Summary 'txn_success' 'count'
        $failedCount = Get-SummaryMetric $run.Summary 'txn_failed' 'count'
        $iterations = Get-SummaryMetric $run.Summary 'iterations' 'count'
        $dropped = Get-SummaryMetric $run.Summary 'dropped_iterations' 'count'
        $checks = Get-SummaryMetric $run.Summary 'checks' 'value'
        $pass = ($null -ne $run.Summary) -and ($run.ExitCode -eq 0) -and ($started -eq 1) -and ($success -eq 1) `
            -and ($failedCount -eq 0) -and ($iterations -eq 1) -and ($dropped -eq 0) -and ($checks -eq 1)
        $script:preflightRows += [pscustomobject]@{
            flow = $flow; expected = 1; started = [int]$started; completed = [int]$iterations
            succeeded = [int]$success; failed = [int]$failedCount; dropped = [int]$dropped
            checks = [math]::Round($checks, 5); exit_code = $run.ExitCode; passed = $pass; log = $run.LogPath
        }
        Write-Host ("[preflight:{0}] success={1}/1 checks={2:P2} exit={3} -> {4}" -f $flow, $success, $checks, $run.ExitCode, $(if ($pass) { '通过' } else { '失败' })) `
            -ForegroundColor $(if ($pass) { 'Green' } else { 'Red' })
        if (-not $pass) { $script:allPreflightPassed = $false }
    }

    function Invoke-Race([string]$mode, [string]$couponId) {
        $name = "race-$mode"
        $raceExpected = if ($mode -eq 'task') { $RaceTasks } else { $RaceCouponStock }
        $attemptLimit = if ($mode -eq 'task') { $RaceAttempts } else { $RaceCouponAttempts }
        $envMap = @{
            RACE_MODE = $mode; RACE_TASK_IDS = ''; RACE_VUS = $RaceVUs
            RACE_ATTEMPTS = $attemptLimit; RACE_EXPECTED_WINS = $raceExpected
            LT_RACE_COUPON_ID = $couponId
        }
        $run = Invoke-CapacityK6 -Name $name -ScriptName 'write-race.js' -Environment $envMap
        $actualAttempts = Get-SummaryMetric $run.Summary 'race_attempts' 'count'
        $wins = Get-SummaryMetric $run.Summary 'race_wins' 'count'
        $conflicts = Get-SummaryMetric $run.Summary 'race_conflicts' 'count'
        $unexpectedCount = Get-SummaryMetric $run.Summary 'race_unexpected' 'count'
        $iterations = Get-SummaryMetric $run.Summary 'iterations' 'count'
        $checks = Get-SummaryMetric $run.Summary 'checks' 'value'
        $httpFailed = Get-SummaryMetric $run.Summary 'http_req_failed' 'value'
        $pass = ($null -ne $run.Summary) -and ($run.ExitCode -eq 0) -and ($actualAttempts -eq $attemptLimit) `
            -and ($iterations -eq $attemptLimit) -and ($wins -eq $raceExpected) -and ($conflicts -eq ($attemptLimit - $raceExpected)) `
            -and ($unexpectedCount -eq 0) -and ($checks -eq 1) -and ($httpFailed -eq 0)
        $script:raceRows += [pscustomobject]@{
            mode = $mode; expected_attempts = $attemptLimit; attempts = [int]$actualAttempts
            expected_wins = $raceExpected; wins = [int]$wins; conflicts = [int]$conflicts
            unexpected = [int]$unexpectedCount; checks = [math]::Round($checks, 5)
            exit_code = $run.ExitCode; passed = $pass; log = $run.LogPath
        }
        Write-Host ("[race:{0}] wins={1}/{2} attempts={3}/{4} checks={5:P2} -> {6}" -f `
            $mode, $wins, $raceExpected, $actualAttempts, $attemptLimit, $checks, $(if ($pass) { '通过' } else { '失败' })) `
            -ForegroundColor $(if ($pass) { 'Green' } else { 'Red' })
        return $pass
    }

    function Measure-Arrival([string]$flow, [int]$offer, [bool]$isLocation, [int]$round) {
        $expected = if ($isLocation) { $offer } else { $offer * $DurationSeconds }
        $rps = if ($isLocation) { $offer / 10.0 } else { [double]$offer }
        $preAllocationFactor = if ($flow -eq 'coupon_release') { 6 } else { 4 }
        $preVUs = [int][math]::Min($MaxVUs, [math]::Max(4, [math]::Ceiling($rps * $preAllocationFactor)))
        $maxVUs = [int][math]::Min($MaxVUs, [math]::Max($preVUs, [math]::Ceiling($rps * 12)))
        $couponId = ''
        if ($flow -in @('coupon', 'couponpay', 'coupon_release')) {
            $couponId = New-CapacityCoupon -Label "$flow-$stamp-r$round" -Quantity ([math]::Max(1000, $expected + 100)) -PerUserLimit 1
        }
        $timeUnit = if ($isLocation) { '10s' } else { '1s' }
        # Stop just before the 10s boundary so k6 does not schedule an extra endpoint tick.
        $duration = '9.999s'
        $envMap = @{
            PHASE = 'arrival'; FLOW = $flow; ITERATIONS = 1; DURATION = $duration
            START_TIME = '1s'; RATE = $offer; TIME_UNIT = $timeUnit; PREALLOCATED_VUS = $preVUs; MAX_VUS = $maxVUs
            ROUND = "$flow-r$round"; ROUND_INDEX = $(if ($flow -eq 'likes') { [array]::IndexOf(@($Rates | ForEach-Object { [int]$_ }), $offer) + 1 } else { $round }); LT_PAY_COUPON_ID = $couponId
        }
        $backendNames = $script:backendMap[$flow]
        $backendIds = @($backendNames | ForEach-Object { $backendPids[$_] })
        $gatewayCpu0 = Get-Cpu @($gatewayPid)
        $backendCpu0 = Get-Cpu $backendIds
        $name = if ($isLocation) { "location-riders-$offer" } else { "$flow-rate-$offer" }
        $run = Invoke-CapacityK6 -Name $name -ScriptName 'write-capacity.js' -Environment $envMap
        $gatewayCpu1 = Get-Cpu @($gatewayPid)
        $backendCpu1 = Get-Cpu $backendIds
        $started = Get-SummaryMetric $run.Summary 'txn_started' 'count'
        $success = Get-SummaryMetric $run.Summary 'txn_success' 'count'
        $failedCount = Get-SummaryMetric $run.Summary 'txn_failed' 'count'
        $iterations = Get-SummaryMetric $run.Summary 'iterations' 'count'
        $dropped = Get-SummaryMetric $run.Summary 'dropped_iterations' 'count'
        $httpFailed = Get-SummaryMetric $run.Summary 'http_req_failed' 'value'
        $checks = Get-SummaryMetric $run.Summary 'checks' 'value'
        $p99Txn = Get-SummaryMetric $run.Summary 'txn_duration' 'p(99)'
        $p99Http = Get-SummaryMetric $run.Summary 'http_req_duration' 'p(99)'
        $httpRate = Get-SummaryMetric $run.Summary 'http_reqs' 'rate'
        $notStarted = [math]::Max(0, $expected - $started)
        $unfinished = [math]::Max(0, $started - $success - $failedCount)
        $pending = Get-SummaryMetric $run.Summary 'coupon_claim_pending' 'count'
        $claimRetries = Get-SummaryMetric $run.Summary 'coupon_claim_retries' 'count'
        $pendingExhausted = Get-SummaryMetric $run.Summary 'coupon_claim_pending_exhausted' 'count'
        $txnErrorRate = if ($started -gt 0) { $failedCount / $started } else { 1.0 }
        $pass = ($null -ne $run.Summary) -and ($run.ExitCode -eq 0) -and ($started -eq $expected) `
            -and ($iterations -eq $expected) -and ($success -eq $expected) -and ($failedCount -eq 0) `
            -and ($dropped -eq 0) -and ($unfinished -eq 0) -and ($checks -eq 1) -and ($httpFailed -eq 0)
        $script:capacityRows += [pscustomobject]@{
            flow = $flow; target_tps = [math]::Round($rps, 1); offered_rate = $offer; time_unit = $timeUnit
            expected = $expected; started = [int]$started; completed = [int]$iterations
            succeeded = [int]$success; failed = [int]$failedCount; dropped = [int]$dropped
            not_started = [int]$notStarted; unfinished = [int]$unfinished
            coupon_202_pending = [int]$pending; coupon_202_retries = [int]$claimRetries
            coupon_202_exhausted = [int]$pendingExhausted
            transaction_error_rate = [math]::Round($txnErrorRate, 5)
            http_error_rate = [math]::Round($httpFailed, 5); check_rate = [math]::Round($checks, 5)
            success_tps = [math]::Round($success / $DurationSeconds, 1); http_req_per_s = [math]::Round($httpRate, 1)
            p99_txn_ms = [math]::Round($p99Txn, 1); p99_http_ms = [math]::Round($p99Http, 1)
            gateway_cpu_s = [math]::Round($gatewayCpu1 - $gatewayCpu0, 1)
            backend_cpu_s = [math]::Round($backendCpu1 - $backendCpu0, 1); preallocated_vus = $preVUs
            max_vus = $maxVUs; exit_code = $run.ExitCode; passed = $pass; log = $run.LogPath
        }
        Write-Host ("[{0}] offer={1}/{2} expected={3} success={4} failed={5} dropped={6} not_started={7} unfinished={8} 202_retry={9} successTPS={10:N1} P99={11:N1}ms -> {12}" -f `
            $flow, $offer, $timeUnit, $expected, $success, $failedCount, $dropped, $notStarted, $unfinished, $claimRetries, ($success / $DurationSeconds), $p99Txn, $(if ($pass) { '通过' } else { '失败' })) `
            -ForegroundColor $(if ($pass) { 'Green' } else { 'Red' })
        return $pass
    }

    foreach ($flow in $preflightFlows) {
        if ($flow -eq 'location') { Start-Sleep -Seconds 10 }
        Add-FlowPreflight $flow
    }
    $script:preflightRows | Export-Csv -LiteralPath (Join-Path $runDir 'preflight-results.csv') -NoTypeInformation -Encoding utf8
    $gatePassed = $script:allPreflightPassed
    $stopReason = if ($gatePassed) { '' } else { '有限业务预检未全部通过，容量测试未启动。' }

    if ($gatePassed) {
        if ($RaceTasks -gt 0 -and $RaceAttempts -lt $RaceTasks) { throw 'RaceAttempts 必须不少于 RaceTasks。' }
        if ($RaceCouponStock -gt 0 -and $RaceCouponAttempts -lt $RaceCouponStock) { throw 'RaceCouponAttempts 必须不少于 RaceCouponStock。' }
        $taskRacePassed = $true
        if ($RaceTasks -gt 0) { $taskRacePassed = Invoke-Race 'task' '' }
        $raceCouponId = New-CapacityCoupon -Label "race-$stamp" -Quantity $RaceCouponStock -PerUserLimit 1
        $couponRacePassed = Invoke-Race 'coupon' $raceCouponId
        $raceGate = $taskRacePassed -and $couponRacePassed
        $script:raceRows | Export-Csv -LiteralPath (Join-Path $runDir 'race-results.csv') -NoTypeInformation -Encoding utf8
        if (-not $raceGate) { $gatePassed = $false; $stopReason = '独立抢单/抢券正确性测试失败，容量测试未启动。' }
    }

    $highestTxnRate = 0
    if ($gatePassed) {
        $round = 0
        foreach ($rate in $Rates) {
            Write-Host "`n===== 目标写事务速率：$rate TPS，持续 ${DurationSeconds}s =====" -ForegroundColor Yellow
            $levelPassed = $true
            foreach ($flow in $Flows) {
                $round++
                if (-not (Measure-Arrival $flow $rate $false $round)) { $levelPassed = $false }
            }
            if ($levelPassed) { $highestTxnRate = $rate }
            else {
                $stopReason = "目标 $rate TPS 档存在失败场景；停止更高事务速率档。"
                break
            }
        }

        $highestLocationRiders = 0
        $locationRound = 10000
        foreach ($riderLevel in $LocationLevels) {
            Write-Host "`n===== 位置上报：$riderLevel 骑手/10s =====" -ForegroundColor Yellow
            $locationRound++
            if (Measure-Arrival 'location' $riderLevel $true $locationRound) {
                $highestLocationRiders = $riderLevel
                Start-Sleep -Seconds 10
            } else {
                $stopReason = "位置上报 $riderLevel 骑手/10s 档未通过；停止更高位置档。"
                break
            }
        }
    } else { $highestLocationRiders = 0 }

    if ($script:capacityRows.Count -gt 0) { $script:capacityRows | Export-Csv -LiteralPath (Join-Path $runDir 'capacity-results.csv') -NoTypeInformation -Encoding utf8 }
    $summaryLines = New-Object System.Collections.Generic.List[string]
    $summaryLines.Add('# CityFlow 本机写链路容量测试')
    $summaryLines.Add('')
    $summaryLines.Add("- 时间：$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss')")
    $summaryLines.Add("- 压测端点：$BaseUrl；每个目标到达率档持续 ${DurationSeconds}s；本机服务端与 k6 同机。")
    $summaryLines.Add('- 事务 TPS 不混加；每个 arrival 是一笔完整业务事务。抢单/抢券正确性使用独立 k6 调用，不纳入吞吐。位置限频仅在预检验证，容量档每名骑手只发送一次首报，不混入预期 429 重放。')
    $summaryLines.Add('- 每个场景预热 1s 后运行 9.999s 到达窗口，避免 10s 边界多调度一次；目标期望数按目标 TPS × 10 计算。仅对合法的 202 processing 使用同一账号与幂等键，最多 5 次、50/100/200/400ms 退避；其他失败不重试。')
    $summaryLines.Add('')
    $summaryLines.Add('## 有限预检')
    $summaryLines.Add('')
    $summaryLines.Add('| 场景 | 完成/期望 | 成功 | 失败 | dropped | 检查率 | 结果 |')
    $summaryLines.Add('|---|---:|---:|---:|---:|---:|---|')
    foreach ($row in $script:preflightRows) {
        $checkPct = '{0:P2}' -f $row.checks
        $summaryLines.Add("| $($row.flow) | $($row.completed)/$($row.expected) | $($row.succeeded) | $($row.failed) | $($row.dropped) | $checkPct | $(if ($row.passed) { '通过' } else { '失败' }) |")
    }
    $summaryLines.Add('')
    $summaryLines.Add('## 到达率结果')
    $summaryLines.Add('')
    $summaryLines.Add('| 场景 | 目标速率 | 成功/期望 | 失败 | dropped | 未启动 | 未完成 | 202 pending/retry/exhausted | 事务错误率 | P99 事务/HTTP ms | TPS | CPU Gateway/服务 s | 结果 |')
    $summaryLines.Add('|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|')
    foreach ($row in $script:capacityRows) {
        $target = if ($row.flow -eq 'location') { "$($row.offered_rate) riders/10s" } else { "$($row.offered_rate) TPS" }
        $txnErrPct = '{0:P2}' -f $row.transaction_error_rate
        $summaryLines.Add("| $($row.flow) | $target | $($row.succeeded)/$($row.expected) | $($row.failed) | $($row.dropped) | $($row.not_started) | $($row.unfinished) | $($row.coupon_202_pending)/$($row.coupon_202_retries)/$($row.coupon_202_exhausted) | $txnErrPct | $($row.p99_txn_ms)/$($row.p99_http_ms) | $($row.success_tps) | $($row.gateway_cpu_s)/$($row.backend_cpu_s) | $(if ($row.passed) { '通过' } else { '失败' }) |")
    }
    $summaryLines.Add('')
    $summaryLines.Add('## 独立正确性竞争')
    $summaryLines.Add('')
    $summaryLines.Add('| 场景 | 成功 | 冲突 | 尝试 | 断言 |')
    $summaryLines.Add('|---|---:|---:|---:|---|')
    foreach ($row in $script:raceRows) { $summaryLines.Add("| $($row.mode) | $($row.wins)/$($row.expected_wins) | $($row.conflicts) | $($row.attempts)/$($row.expected_attempts) | $(if ($row.passed) { '通过' } else { '失败' }) |") }
    $summaryLines.Add('')
    $summaryLines.Add('## 容量结论')
    $summaryLines.Add('')
    if ($highestTxnRate -gt 0) { $summaryLines.Add("最高完整通过的写事务目标速率：**$highestTxnRate TPS/每条链路**。") }
    else { $summaryLines.Add('没有写事务速率档满足全部通过条件。') }
    if ($highestLocationRiders -gt 0) { $summaryLines.Add("最高完整通过的位置上报档：**$highestLocationRiders 骑手/10s（$([math]::Round($highestLocationRiders / 10.0, 1)) TPS）**。") }
    if ($stopReason) { $summaryLines.Add(''); $summaryLines.Add("停止原因：$stopReason") }
    $summaryLines.Add('')
    $summaryLines.Add('容量档通过条件：目标迭代全部启动并完成、业务事务全部成功、checks=100%、HTTP 错误率=0、dropped_iterations=0、未完成事务=0、k6 退出码为 0。压测端 dropped 代表本机没有按目标调度完成，不归因于服务端容量。')
    Set-Content -LiteralPath (Join-Path $runDir 'capacity-summary.md') -Value ($summaryLines -join "`r`n") -Encoding utf8

    if (-not $SkipCleanup) {
        Write-Host "`n清理本轮遗留的未完成 LOADTEST 任务..."
        $cancelled = 0
        foreach ($token in $userTokens) {
            try {
                $list = Invoke-Api -Method Get -Path '/api/v1/tasks?status=OPEN&limit=200' -Token $token
                foreach ($task in @($list.data)) {
                    if ($task.title -like "LOADTEST*$stamp*") {
                        try { Invoke-Api -Method Delete -Path "/api/v1/tasks/$($task.id)" -Token $token | Out-Null; $cancelled++ } catch { }
                    }
                }
            } catch { }
        }
        foreach ($token in $riderTokens) {
            foreach ($status in @('CLAIMED', 'ARRIVED', 'PROCESSING')) {
                try {
                    $list = Invoke-Api -Method Get -Path "/api/v1/tasks?status=$status&limit=200" -Token $token
                    foreach ($task in @($list.data)) {
                        if ($task.title -like "LOADTEST*$stamp*") {
                            try { Invoke-Api -Method Post -Path "/api/v1/tasks/$($task.id)/status" -Token $token -Body @{ status = 'CANCELLED' } | Out-Null; $cancelled++ } catch { }
                        }
                    }
                } catch { }
            }
        }
        Write-Host "已取消 $cancelled 条未完成任务；已完成任务与结算保留。"
    }

    $script:CapacityExitCode = if (($script:preflightRows | Where-Object { -not $_.passed }).Count -gt 0 -or `
        ($script:raceRows | Where-Object { -not $_.passed }).Count -gt 0 -or ($script:capacityRows | Where-Object { -not $_.passed }).Count -gt 0) { 2 } else { 0 }
    Write-Host "`n完成。容量报告：$(Join-Path $runDir 'capacity-summary.md')" -ForegroundColor Cyan
}

Write-Host ''
if ($CapacityMode) {
    Write-Host 'CityFlow 写链路目标到达率容量测试' -ForegroundColor Cyan
    Write-Host "目标速率：$($Rates -join ', ') TPS；位置档：$($LocationLevels -join ', ') 骑手/10s；单档 10s"
} else {
    Write-Host 'CityFlow 写链路一键压测（支付 / 生命周期 / 抢单 / 点赞 / 位置 / 领券 / 带券支付）' -ForegroundColor Cyan
}
Write-Host "结果目录：$runDir"
Write-Host "参数：duration=${DurationSeconds}s pay_vus=$PayVUs life_vus=$LifeVUs like_vus=$LikeVUs loc_riders=$LocRiders race=$RaceTasks x $RaceAttempts claim_vus=$ClaimVUs couponpay_vus=$CouponPayVUs release_vus=$ReleaseVUs 抢券库存=$RaceCouponStock x $RaceCouponAttempts"
Write-Host ''

try {
    # 1. 基础服务 + 独立 Benchmark Gateway（与 run-qps 相同的口径）。
    $requiredPorts = @(8090, 8091, 8092, 8094, 8095, 8097, 8098)
    $missingPorts = @($requiredPorts | Where-Object { -not (Test-Port $_) })
    if ($missingPorts.Count -gt 0 -and -not $SkipStartStack) {
        Write-Host "检测到未启动端口：$($missingPorts -join ', ')，正在拉起 CityFlow stack..." -ForegroundColor Yellow
        # 与 start-local.ps1 一致：dev 压测栈开启 mock 支付（仅 dev/test 模式允许）。
        $env:CITYFLOW_PAYMENT_ALLOW_MOCK_PAY = 'true'
        & (Join-Path $PSScriptRoot 'start-stack.ps1')
        $missingPorts = @($requiredPorts | Where-Object { -not (Test-Port $_) })
    }
    foreach ($port in $requiredPorts) {
        if (-not (Test-Port $port)) { throw "基础服务端口 $port 没有监听。请先启动全部微服务。" }
    }

    $baseUri = [Uri]$BaseUrl
    if ($baseUri.Host -notin @('127.0.0.1', 'localhost')) { throw '本脚本只负责本机压测。' }
    $benchPort = [int]$baseUri.Port
    if ($benchPort -eq 8087) { throw '8087 是默认限流口（100 RPS），请用 18088。' }

    if (-not (Test-Port $benchPort)) {
        $gatewayExe = Join-Path $Root 'bin\gateway.exe'
        $template = Join-Path $Root 'app\gateway\cmd\api\etc\gateway-api.yaml'
        if (-not (Test-Path -LiteralPath $gatewayExe)) { throw "找不到 Gateway：$gatewayExe" }
        $configPath = Join-Path $runDir "bench-gateway-$benchPort.yaml"
        $cfg = Get-Content -LiteralPath $template -Raw
        $cfg = $cfg -replace '(?m)^Port: 8087\r?$', "Port: $benchPort"
        $cfg = $cfg -replace '(?m)^MaxConns: 200\r?$', 'MaxConns: 2000'
        $cfg = $cfg -replace '(?m)^RateLimitRPS: 100\r?$', 'RateLimitRPS: 30000'
        $cfg = $cfg -replace '(?m)^RateLimitBurst: 200\r?$', 'RateLimitBurst: 60000'
        if ($cfg -notmatch "(?m)^Port: $benchPort\r?$") { throw "Gateway 模板端口替换失败，请检查 $template 的 Port 行。" }
        Set-Content -LiteralPath $configPath -Value $cfg -Encoding utf8
        $gatewayProc = Start-Process -FilePath $gatewayExe -ArgumentList @('-f', "`"$configPath`"") `
            -WorkingDirectory $Root -PassThru `
            -RedirectStandardOutput (Join-Path $runDir 'gateway.stdout.log') `
            -RedirectStandardError (Join-Path $runDir 'gateway.stderr.log')
        $deadline = (Get-Date).AddSeconds(60)
        $gatewayReady = $false
        while ((Get-Date) -lt $deadline) {
            if (Test-Port $benchPort) {
                try {
                    $health = Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/healthz" -TimeoutSec 3
                    if ($health.StatusCode -eq 200) { $gatewayReady = $true; break }
                } catch { }
            }
            if ($gatewayProc.HasExited) {
                $tail = (Get-Content -LiteralPath (Join-Path $runDir 'gateway.stderr.log') -Tail 20 -ErrorAction SilentlyContinue) -join "`n"
                throw "Benchmark Gateway 启动失败，退出码 $($gatewayProc.ExitCode)。日志：`n$tail"
            }
            Start-Sleep -Milliseconds 500
        }
        if (-not $gatewayReady) { throw "Benchmark Gateway 60 秒内未通过 healthz：$BaseUrl。" }
        Write-Host "已启动独立 Benchmark Gateway：$BaseUrl"
    }

    $gatewayPid = Get-PortPid $benchPort
    $backendPids = @{
        task = (Get-PortPid 8091); payment = (Get-PortPid 8094); discovery = (Get-PortPid 8092)
        reaction = (Get-PortPid 8097); tracking = (Get-PortPid 8095); identity = (Get-PortPid 8090)
        promotion = (Get-PortPid 8098)
    }

    # 2. 专用压测账号（固定邮箱，跨次复用，不污染演示账号）。admin 只用于建账号。
    $adminToken = Login-Token 'admin@cityflow.local'
    # 账号池 = 用户 + 骑手。券场景每个 VU 独占一个账号（同账号并发领同一张券会撞
    # claim_no 唯一键，制造假 409），抢领库存也需要足够多的不同账号。
    $poolNeeded = [math]::Max($ClaimVUs, [math]::Max($CouponPayVUs + $ReleaseVUs, $RaceCouponStock))
    $riderCount = [math]::Max([math]::Max($LifeVUs, $LocRiders), [math]::Max($RaceVUs, [math]::Max(1, $poolNeeded - $UserCount)))
    $userTokens = @()
    $riderTokens = @()
    $userEmails = @()
    $riderEmails = @()
    $accountPrefix = if ($CapacityMode) { 'lt-cap' } else { 'lt' }
    Write-Host "准备压测账号：$UserCount 个用户 + $riderCount 个骑手（$accountPrefix 专用账号）..."
    for ($i = 1; $i -le $UserCount; $i++) {
        $email = "$accountPrefix-user-$('{0:d3}' -f $i)@cityflow.local"
        $userEmails += $email
        $token = Try-LoginToken $email
        if (-not $token) {
            try {
                Invoke-Api -Method Post -Path '/api/v1/platform/users' -Token $adminToken `
                    -Body @{ email = $email; password = $Password; name = "压测用户$i"; phone = ''; role = 'USER' } | Out-Null
            } catch {
                if ((Get-HttpStatus $_) -notin @(400, 409)) { throw }
            }
            $token = Login-Token $email
        }
        $userTokens += $token
    }
    for ($i = 1; $i -le $riderCount; $i++) {
        $email = "$accountPrefix-rider-$('{0:d3}' -f $i)@cityflow.local"
        $riderEmails += $email
        $token = Try-LoginToken $email
        if (-not $token) {
            try {
                Invoke-Api -Method Post -Path '/api/v1/platform/users' -Token $adminToken `
                    -Body @{ email = $email; password = $Password; name = "压测骑手$i"; phone = ''; role = 'RIDER' } | Out-Null
            } catch {
                if ((Get-HttpStatus $_) -notin @(400, 409)) { throw }
            }
            $token = Login-Token $email
        }
        $riderTokens += $token
        # 首次 SetAvailability 会自动建骑手档案；随后把并发上限提到 20。
        Invoke-Api -Method Put -Path '/api/v1/riders/me/status' -Token $token -Body @{ status = 'AVAILABLE' } | Out-Null
        Invoke-Api -Method Put -Path '/api/v1/riders/me' -Token $token -Body @{
            display_name = "压测骑手$i"; vehicle_type = 'E_BIKE'; skills = @('DELIVERY')
            service_area = '桂林'; max_distance_meters = 5000; max_concurrent_tasks = 20
        } | Out-Null
    }
    Write-Host '账号就绪。'

    # 3. 商家 ID（点赞用）。取热门榜，空则跳过商家点赞、只测通用表态。
    $merchantIds = @()
    try {
        $hot = Invoke-Api -Method Get -Path '/api/v1/merchants/hot?category=FOOD&limit=50' -Token $userTokens[0]
        $items = $null
        foreach ($key in @('data', 'items', 'merchants')) {
            if ($hot.PSObject.Properties[$key]) { $items = $hot.$key; break }
        }
        if ($items) {
            foreach ($m in $items) {
                $id = $null
                foreach ($key in @('id', 'merchant_id')) {
                    if ($m.PSObject.Properties[$key]) { $id = [string]$m.$key; break }
                }
                if ($id) { $merchantIds += $id }
            }
        }
    } catch { Write-Host "热门商家获取失败：$($_.Exception.Message)" -ForegroundColor Yellow }
    if ($merchantIds.Count -eq 0) {
        # 热门榜可能为空（当月无点赞快照）；兜底用 admin 商家列表。
        try {
            $all = Invoke-Api -Method Get -Path '/api/v1/platform/merchants?limit=50' -Token $adminToken
            $items = $null
            foreach ($key in @('data', 'items', 'merchants')) {
                if ($all.PSObject.Properties[$key]) { $items = $all.$key; break }
            }
            foreach ($m in @($items)) {
                if ($m.PSObject.Properties['id'] -and $m.id) { $merchantIds += [string]$m.id }
            }
        } catch { Write-Host "商家列表兜底失败：$($_.Exception.Message)" -ForegroundColor Yellow }
    }
    if ($merchantIds.Count -eq 0) { Write-Host '没有可用商家，本次只测通用表态（reactions）。' -ForegroundColor Yellow }
    else { Write-Host "商家点赞目标：$($merchantIds.Count) 家" }
    if ($CapacityMode -and $Flows -contains 'likes' -and $merchantIds.Count -eq 0) {
        throw '容量测试的 likes 场景需要至少一个有效商家，避免把 Reaction 单接口误记为双写链路。'
    }

    # 4. mock-pay 预检。AllowMockPay=false 时直接报错并给出开启方法。
    function New-PaidTask {
        param([string]$Token, [string]$Tag)
        $task = Invoke-Api -Method Post -Path '/api/v1/tasks' -Token $Token -Body @{
            title = "LOADTEST $Tag"; description = 'write-path benchmark'; type = 'DELIVERY'; priority = 1
            pickup = '桂林电子科技大学金鸡岭校区'; destination = '桂林市中心广场'
            pickup_location = @{ latitude = 25.281; longitude = 110.292 }
            destination_location = @{ latitude = 25.274; longitude = 110.295 }
            quoted_amount_fen = 100; contact_name = '压测账号'; contact_phone = '13800000000'
        }
        $charge = Invoke-Api -Method Post -Path "/api/v1/tasks/$($task.id)/payment" -Token $Token -Body @{}
        $payId = $charge.payment.id
        try {
            Invoke-Api -Method Post -Path "/api/v1/payments/$payId/mock-pay" -Token $Token | Out-Null
        } catch {
            if ((Get-HttpStatus $_) -eq 403) {
                if ($CapacityMode) {
                    Restart-CapacityPaymentMock
                    try { Invoke-Api -Method Post -Path "/api/v1/payments/$payId/mock-pay" -Token $Token | Out-Null }
                    catch { throw "Payment 重启并启用 mock-pay 后，预检订单重试仍失败：$($_.Exception.Message)" }
                } else {
                    throw 'mock-pay 被拒绝（403）：Payment 未开启 AllowMockPay。请用 scripts\microservices\start-local.ps1 启动，或设置 CITYFLOW_PAYMENT_ALLOW_MOCK_PAY=true 后重启 payment 服务。'
                }
            }
            elseif ((Get-HttpStatus $_) -ne 403) { throw }
        }
        return [string]$task.id
    }
    Write-Host 'mock-pay 预检...'
    New-PaidTask -Token $userTokens[0] -Tag "preflight-$stamp" | Out-Null
    Write-Host '预检通过。'

    # 5. 抢单竞争用的已支付 OPEN 任务。
    $raceTaskIds = @()
    if ($CapacityMode -or $Scenarios -contains 'race') {
        Write-Host "准备 $RaceTasks 张抢单竞争任务..."
        for ($i = 1; $i -le $RaceTasks; $i++) {
            $raceTaskIds += (New-PaidTask -Token $userTokens[($i - 1) % $userTokens.Count] -Tag "race-$stamp-$i")
        }
    }

    # 5.5 优惠券场景：直插两张 LOADTEST 专用券（无创建券的 HTTP 接口），并清 Redis 库存闸门。
    #     LTPAY 大库存供吞吐/带券支付；LTRACE 限量供抢领正确性。不触碰演示券。
    $ltPayCouponId = 'aaaaaaaa-0000-4000-8000-0000000000c1'
    $ltRaceCouponId = 'aaaaaaaa-0000-4000-8000-0000000000c2'
    $needCoupons = (-not $CapacityMode) -and (($Scenarios -contains 'coupon') -or ($Scenarios -contains 'couponpay'))
    if ($needCoupons) {
        if (($userTokens.Count + $riderTokens.Count) -lt $RaceCouponStock) {
            throw "抢领券库存 $RaceCouponStock 大于可用账号数 $($userTokens.Count + $riderTokens.Count)，无法断言恰好领完。请增大 -LocRiders 或减小 -RaceCouponStock。"
        }
        $envFile = Join-Path $Root '.env'
        if (-not (Test-Path -LiteralPath $envFile)) { throw "找不到 .env（需要 PROMOTION_DATABASE_DSN）：$envFile" }
        $dsnLine = (Get-Content -LiteralPath $envFile | Where-Object { $_ -match '^PROMOTION_DATABASE_DSN=' } | Select-Object -First 1)
        if (-not $dsnLine) { throw '.env 缺少 PROMOTION_DATABASE_DSN。' }
        $dsn = $dsnLine.Substring('PROMOTION_DATABASE_DSN='.Length).Trim().Trim('"')
        if ($dsn -notmatch '^([^:]+):([^@]*)@tcp\([^)]+\)/([^?]+)') { throw 'PROMOTION_DATABASE_DSN 格式无法解析（期望 user:pass@tcp(host:port)/db）。' }
        $dbUser = $Matches[1]; $dbPass = $Matches[2]; $dbName = $Matches[3]
        $sql = @"
INSERT IGNORE INTO coupons (id,code,title,type,value_fen,total_quantity,per_user_limit,status,applicable_task_types,starts_at,ends_at) VALUES
('$ltPayCouponId','LTPAY','LOADTEST pay coupon','AMOUNT',100,1000000,1000000,'ACTIVE','[]','2026-01-01 00:00:00','2027-12-31 23:59:59'),
('$ltRaceCouponId','LTRACE','LOADTEST race coupon','AMOUNT',100,$RaceCouponStock,1,'ACTIVE','[]','2026-01-01 00:00:00','2027-12-31 23:59:59');
DELETE FROM coupon_claims WHERE coupon_id IN ('$ltPayCouponId','$ltRaceCouponId');
UPDATE coupons SET claimed_count=0, total_quantity=1000000, status='ACTIVE' WHERE id='$ltPayCouponId';
UPDATE coupons SET claimed_count=0, total_quantity=$RaceCouponStock, status='ACTIVE' WHERE id='$ltRaceCouponId';
"@
        Write-Host '准备 LOADTEST 优惠券（SQL 直插 + 重置库存）...'
        $mysqlOut = & docker exec --env "MYSQL_PWD=$dbPass" cityflow-mysql mysql "--user=$dbUser" $dbName --default-character-set=utf8mb4 -e $sql 2>&1
        if ($LASTEXITCODE -ne 0) { throw "优惠券 SQL 准备失败（docker exec cityflow-mysql）：$mysqlOut" }
        # 清掉上一轮可能残留的库存闸门缓存（remaining=0 会让本轮全部 409）。
        $redisPassLine = (Get-Content -LiteralPath $envFile | Where-Object { $_ -match '^REDIS_PASSWORD=' } | Select-Object -First 1)
        $redisPass = ''
        if ($redisPassLine) { $redisPass = $redisPassLine.Substring('REDIS_PASSWORD='.Length).Trim().Trim('"') }
        $redisArgs = @('exec', 'cityflow-redis', 'redis-cli')
        if ($redisPass) { $redisArgs += @('-a', $redisPass, '--no-auth-warning') }
        $redisArgs += @('DEL', "prs:coupon:$ltPayCouponId", "prs:coupon:$ltRaceCouponId")
        & docker @redisArgs | Out-Null
        if ($LASTEXITCODE -ne 0) { throw '清理 Redis 优惠券闸门缓存失败（docker exec cityflow-redis）。' }
        Write-Host "优惠券就绪：LTPAY 库存 1000000 / LTRACE 库存 $RaceCouponStock（每人限 1）。"
    }

    # 6. Windows 单个进程环境块有长度上限；大账号池改从临时 JSON 文件供 k6 初始化读取。
    $tokenBundlePath = Join-Path $env:TEMP "cityflow-loadtest-$stamp-$([guid]::NewGuid().ToString('N')).json"
    $tokenBundle = @{
        USER_TOKENS = @($userTokens)
        RIDER_TOKENS = @($riderTokens)
        MERCHANT_IDS = @($merchantIds)
        RACE_TASK_IDS = @($raceTaskIds)
    } | ConvertTo-Json -Depth 8 -Compress
    [System.IO.File]::WriteAllText($tokenBundlePath, $tokenBundle, [System.Text.UTF8Encoding]::new($false))

    # 6. k6 环境。JWT 不进入命令行、日志、summary 或持久化结果目录。
    $env:BASE_URL = $BaseUrl
    $env:STAMP = $stamp
    $env:DURATION = "${DurationSeconds}s"
    $env:TOKEN_BUNDLE_FILE = $tokenBundlePath
    foreach ($name in @('USER_TOKENS', 'RIDER_TOKENS', 'MERCHANT_IDS', 'RACE_TASK_IDS')) {
        Remove-Item "Env:$name" -ErrorAction SilentlyContinue
    }
    $env:PAY_VUS = [string]$PayVUs
    $env:LIFE_VUS = [string]$LifeVUs
    $env:LIKE_VUS = [string]$LikeVUs
    $env:LOC_RIDERS = [string]$LocRiders
    $env:LOC_REPLAY_SAMPLES = '1'
    $env:DURATION_SECONDS = [string]$DurationSeconds
    $env:LOCATION_MAX_DURATION = "$($DurationSeconds + 3)s"
    $env:COUPON_RACE_START = "$($DurationSeconds + 10)s"
    $env:RACE_VUS = [string]$RaceVUs
    $env:RACE_ATTEMPTS = [string]$RaceAttempts
    $env:CLAIM_VUS = [string]$ClaimVUs
    $env:CP_VUS = [string]$CouponPayVUs
    $env:RELEASE_VUS = [string]$ReleaseVUs
    $env:RACE_COUPON_ATTEMPTS = [string]$RaceCouponAttempts
    $env:LT_PAY_COUPON_ID = $ltPayCouponId
    $env:LT_RACE_COUPON_ID = $ltRaceCouponId
    $env:LT_RACE_STOCK = [string]$RaceCouponStock

    try {
        $health = Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/healthz" -TimeoutSec 5
        if ($health.StatusCode -ne 200) { throw "HTTP $($health.StatusCode)" }
    } catch {
        throw "Benchmark Gateway 在开始压测前未通过 healthz 检查：$($_.Exception.Message)"
    }

    if ($CapacityMode) {
        Invoke-CapacitySuite
        if ($script:CapacityExitCode -ne 0) { exit $script:CapacityExitCode }
        return
    }

    $defs = @(
        @{ Key = 'couponpay'; Script = 'coupon-payment.js';  Tx = 'coupon_pay_tx'; Backends = @('task', 'payment', 'promotion'); Desc = '带券支付+退款释放券' },
        @{ Key = 'payment';   Script = 'payment-write.js';   Tx = 'payment_tx';   Backends = @('task', 'payment'); Desc = '支付写事务（创建任务+支付单+mock支付）' },
        @{ Key = 'lifecycle'; Script = 'task-lifecycle.js'; Tx = 'lifecycle_tx'; Backends = @('task', 'payment'); Desc = '任务全生命周期（创建→支付→抢单→完成）' },
        @{ Key = 'race';      Script = 'claim-race.js';      Tx = 'claim_wins';   Backends = @('task'); Desc = '抢单竞争正确性' },
        @{ Key = 'likes';     Script = 'likes-reactions.js'; Tx = 'reaction_tx';  Backends = @('discovery', 'reaction'); Desc = '点赞/表态写' },
        @{ Key = 'location';  Script = 'location-report.js'; Tx = 'location_tx';  Backends = @('tracking'); Desc = '位置上报（10s/骑手限频）' },
        @{ Key = 'coupon';    Script = 'coupon-claim.js';    Tx = 'coupon_claim_tx'; Backends = @('promotion'); Desc = '领券写（幂等吞吐+限量抢领）' }
    )

    $rows = @()
    $correctness = @()
    $cleanupWarning = ''
    foreach ($def in $defs) {
        if ($Scenarios -notcontains $def.Key) { continue }
        if (-not (Test-Port $benchPort)) { throw "Benchmark Gateway $BaseUrl 已退出；停止后续场景并保留当前结果。" }
        $script = Join-Path $PSScriptRoot $def.Script
        if (-not (Test-Path -LiteralPath $script)) { throw "找不到场景脚本：$script" }
        $summaryPath = Join-Path $runDir "$($def.Key)-summary.json"
        $logPath = Join-Path $runDir "$($def.Key).log"

        $beIds = @($def.Backends | ForEach-Object { $backendPids[$_] })
        $gw0 = Get-Cpu @($gatewayPid)
        $be0 = Get-Cpu $beIds
        Write-Host ''
        Write-Host "[$($def.Key)] $($def.Desc) ..." -ForegroundColor Cyan
        $stdoutPath = Join-Path $runDir "$($def.Key).stdout.tmp"
        $stderrPath = Join-Path $runDir "$($def.Key).stderr.tmp"
        $k6Args = @('run', '--summary-export', $summaryPath, $script)
        $quotedK6Args = foreach ($arg in $k6Args) {
            if ($arg -match '[\s"]') { '"' + ($arg -replace '"', '\"') + '"' } else { $arg }
        }
        $k6Proc = Start-Process -FilePath $K6 -ArgumentList ($quotedK6Args -join ' ') `
            -WorkingDirectory $PSScriptRoot -PassThru -Wait -NoNewWindow `
            -RedirectStandardOutput $stdoutPath -RedirectStandardError $stderrPath
        $k6Exit = [int]$k6Proc.ExitCode
        $logParts = @()
        if (Test-Path -LiteralPath $stdoutPath) { $logParts += Get-Content -LiteralPath $stdoutPath }
        if (Test-Path -LiteralPath $stderrPath) { $logParts += Get-Content -LiteralPath $stderrPath }
        $logParts | Set-Content -LiteralPath $logPath -Encoding utf8
        Remove-Item -LiteralPath $stdoutPath, $stderrPath -Force -ErrorAction SilentlyContinue
        if ($k6Exit -ne 0) {
            Write-Host "[$($def.Key)] k6 exit=$k6Exit（阈值越线或场景错误）；保留 summary 并继续后续场景。" -ForegroundColor Yellow
        }
        $gw1 = Get-Cpu @($gatewayPid)
        $be1 = Get-Cpu $beIds

        if (-not (Test-Path -LiteralPath $summaryPath)) {
            Write-Host "[$($def.Key)] k6 没有生成 summary，exit=$k6Exit，详见 $logPath" -ForegroundColor Yellow
            continue
        }
        $summary = Get-Content -LiteralPath $summaryPath -Raw | ConvertFrom-Json
        if ($summary.setup_data) {
            # 防御性清理：本套脚本不返回 token，但统一抹掉可能的敏感字段。
            foreach ($field in @('token', 'tokens', 'userTokens', 'riderTokens')) {
                if ($summary.setup_data.PSObject.Properties[$field]) { $summary.setup_data.$field = '' }
            }
            $summary | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath $summaryPath -Encoding utf8
        }

        $txRate = Get-MetricNumber $summary.metrics.($def.Tx) 'rate'
        $txCount = Get-MetricNumber $summary.metrics.($def.Tx) 'count'
        $httpRate = Get-MetricNumber $summary.metrics.http_reqs 'rate'
        $p99 = Get-MetricNumber $summary.metrics.http_req_duration 'p(99)'
        $checkRate = Get-MetricNumber $summary.metrics.checks 'value'
        $failRate = Get-MetricNumber $summary.metrics.http_req_failed 'value'

        $row = [pscustomobject]@{
            scenario = $def.Key; description = $def.Desc
            tx_per_s = [math]::Round($txRate, 1); tx_count = [int]$txCount
            http_req_per_s = [math]::Round($httpRate, 1)
            p99_ms = [math]::Round($p99, 1)
            check_rate = [math]::Round($checkRate, 4)
            unexpected_error_rate = [math]::Round($failRate, 4)
            gateway_cpu_s = [math]::Round($gw1 - $gw0, 1)
            backend_cpu_s = [math]::Round($be1 - $be0, 1)
            exit_code = $k6Exit
        }
        $rows += $row
        Write-Host ("[{0}] TPS={1:N1}  HTTP={2:N1} req/s  P99={3:N1}ms  检查={4:P2}  意外错误率={5:P2}" -f `
            $def.Key, $row.tx_per_s, $row.http_req_per_s, $row.p99_ms, $row.check_rate, $row.unexpected_error_rate)

        if ($def.Key -eq 'race') {
            $wins = [int]$txCount
            $conflicts = [int](Get-MetricNumber $summary.metrics.claim_conflicts 'count')
            $pass = ($wins -eq $RaceTasks)
            $correctness += [pscustomobject]@{ item = '抢单恰好一次'; expect = "$RaceTasks 次成功"; actual = "$wins 成功 / $conflicts 冲突"; pass = $pass }
            if ($pass) { Write-Host "抢单正确性通过：$RaceTasks 张任务各被抢到恰好一次。" -ForegroundColor Green }
            else { Write-Host "抢单正确性失败：成功 $wins 次，应为 $RaceTasks 次！" -ForegroundColor Red }
        }
        if ($def.Key -eq 'payment') {
            $replays = [int](Get-MetricNumber $summary.metrics.payment_replay_ok 'count')
            $pass = ($replays -eq [int]$txCount -and $txCount -gt 0)
            $correctness += [pscustomobject]@{ item = '支付单幂等重放'; expect = '每次重放复用同一订单'; actual = "$replays / $([int]$txCount)"; pass = $pass }
        }
        if ($def.Key -eq 'likes') {
            $likeRate = Get-MetricNumber $summary.metrics.merchant_like_tx 'rate'
            $rows[-1] | Add-Member -NotePropertyName merchant_like_per_s -NotePropertyValue ([math]::Round($likeRate, 1))
            Write-Host ("商家点赞 TPS={0:N1}（MySQL 事实表）；通用表态 TPS={1:N1}（Redis）" -f $likeRate, $txRate)
        }
        if ($def.Key -eq 'location') {
            $throttle = [int](Get-MetricNumber $summary.metrics.location_throttle_ok 'count')
            $replayCount = [int](Get-MetricNumber $summary.metrics.location_replay_checked 'count')
            $pass = ($replayCount -gt 0 -and $throttle -eq $replayCount)
            $correctness += [pscustomobject]@{ item = '10s 限频生效'; expect = '限量重放探针均收到 429'; actual = "$throttle / $replayCount"; pass = $pass }
            Write-Host ("理论容量 ≈ 骑手数/10s = {0:N1} TPS；实测 {1:N1} TPS" -f ($LocRiders / 10.0), $txRate)
        }
        if ($def.Key -eq 'coupon') {
            $replays = [int](Get-MetricNumber $summary.metrics.coupon_claim_replay_ok 'count')
            $passReplay = ($replays -eq [int]$txCount -and $txCount -gt 0)
            $correctness += [pscustomobject]@{ item = '领券幂等重放'; expect = '同键重放返回同一张券、不重复扣库存'; actual = "$replays / $([int]$txCount)"; pass = $passReplay }
            $wins = [int](Get-MetricNumber $summary.metrics.coupon_claim_wins 'count')
            $conflicts = [int](Get-MetricNumber $summary.metrics.coupon_claim_conflicts 'count')
            $passRace = ($wins -eq $RaceCouponStock)
            $correctness += [pscustomobject]@{ item = '限量券恰好领完'; expect = "$RaceCouponStock 次成功（库存=成功数，每人限1）"; actual = "$wins 成功 / $conflicts 冲突"; pass = $passRace }
            if ($passRace) { Write-Host "抢领正确性通过：库存 $RaceCouponStock 恰好被领完，无超发。" -ForegroundColor Green }
            else { Write-Host "抢领正确性失败：成功 $wins 次，应为 $RaceCouponStock 次！" -ForegroundColor Red }
        }
        if ($def.Key -eq 'couponpay') {
            $discounts = [int](Get-MetricNumber $summary.metrics.coupon_discount_ok 'count')
            $passDiscount = ($discounts -eq [int]$txCount -and $txCount -gt 0)
            $correctness += [pscustomobject]@{ item = '带券金额正确'; expect = '每单折扣100分、实付900分、券归属正确'; actual = "$discounts / $([int]$txCount)"; pass = $passDiscount }
            $releases = [int](Get-MetricNumber $summary.metrics.coupon_release_tx 'count')
            $releaseRate = Get-MetricNumber $summary.metrics.coupon_release_tx 'rate'
            $rows[-1] | Add-Member -NotePropertyName coupon_release_per_s -NotePropertyValue ([math]::Round($releaseRate, 1))
            $passRelease = ($releases -gt 0)
            $correctness += [pscustomobject]@{ item = '退款释放优惠券'; expect = '取消已支付任务→退款→券回到 UNUSED'; actual = "$releases 次闭环成功"; pass = $passRelease }
            Write-Host ("带券支付 TPS={0:N1}；退款释放闭环 {1} 次（{2:N1}/s）" -f $txRate, $releases, $releaseRate)
        }
    }

    $correctnessPass = @($correctness | Where-Object { -not $_.pass }).Count -eq 0
    foreach ($row in $rows) {
        $row | Add-Member -NotePropertyName correctness_pass -NotePropertyValue $correctnessPass -Force
    }
    if ($rows.Count -gt 0) { $rows | Export-Csv -LiteralPath (Join-Path $runDir 'results.csv') -NoTypeInformation -Encoding utf8 }

    # 7. 清理：取消本次遗留的 OPEN/进行中 LOADTEST 任务。已完成任务是真实历史，保留。
    if (-not $SkipCleanup) {
        Write-Host ''
        if (-not (Test-Port $benchPort)) {
            $cleanupWarning = 'Benchmark Gateway 不可用，跳过在线任务清理；未完成的 LOADTEST 任务保留在测试数据中。'
            Write-Host $cleanupWarning -ForegroundColor Yellow
        } else {
            Write-Host '清理遗留的未完成 LOADTEST 任务...'
            $cancelled = 0
            foreach ($token in $userTokens) {
                try {
                    $list = Invoke-Api -Method Get -Path '/api/v1/tasks?status=OPEN&limit=200' -Token $token
                    foreach ($t in @($list.data)) {
                        if ($t.title -like "LOADTEST*$stamp*") {
                            try { Invoke-Api -Method Delete -Path "/api/v1/tasks/$($t.id)" -Token $token | Out-Null; $cancelled++ } catch { }
                        }
                    }
                } catch { }
            }
            foreach ($token in $riderTokens) {
                foreach ($status in @('CLAIMED', 'ARRIVED', 'PROCESSING')) {
                    try {
                        $list = Invoke-Api -Method Get -Path "/api/v1/tasks?status=$status&limit=200" -Token $token
                        foreach ($t in @($list.data)) {
                            if ($t.title -like "LOADTEST*$stamp*") {
                                try { Invoke-Api -Method Post -Path "/api/v1/tasks/$($t.id)/status" -Token $token -Body @{ status = 'CANCELLED' } | Out-Null; $cancelled++ } catch { }
                            }
                        }
                    } catch { }
                }
            }
            Write-Host "已取消 $cancelled 条未完成任务（已完成任务与结算保留为历史事实）。"
        }
    }

    # 8. summary.md
    $lines = New-Object System.Collections.Generic.List[string]
    $lines.Add('# CityFlow 写链路压测结果')
    $lines.Add('')
    $lines.Add("- 时间：$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss')")
    $lines.Add("- 地址：$BaseUrl")
    $lines.Add("- 参数：各场景 ${DurationSeconds}s；pay_vus=$PayVUs life_vus=$LifeVUs like_vus=$LikeVUs loc_riders=$LocRiders claim_vus=$ClaimVUs couponpay_vus=$CouponPayVUs release_vus=$ReleaseVUs；抢单 $RaceTasks 任务 x $RaceAttempts 次尝试；抢券库存 $RaceCouponStock x $RaceCouponAttempts 次尝试")
    $lines.Add('- 机器：本机同时运行全部服务与压测客户端；结果是本机相对容量，不是线上上限。')
    $lines.Add('- 支付渠道为 MOCK（AllowMockPay 仅 dev/test 开启）；金额由服务端从任务报价读取。')
    if ($cleanupWarning) { $lines.Add("- 清理状态：$cleanupWarning") }
    $lines.Add('')
    $lines.Add('## 结果')
    $lines.Add('')
    $lines.Add('| 场景 | 说明 | TPS | HTTP req/s | P99 ms | 检查通过率 | 意外错误率 | Gateway CPU s | 后端 CPU s |')
    $lines.Add('|---|---|---:|---:|---:|---:|---:|---:|---:|')
    foreach ($row in $rows) {
        $lines.Add(("| {0} | {1} | {2:N1} | {3:N1} | {4:N1} | {5:P2} | {6:P2} | {7:N1} | {8:N1} |" -f `
            $row.scenario, $row.description, $row.tx_per_s, $row.http_req_per_s, $row.p99_ms, $row.check_rate, $row.unexpected_error_rate, $row.gateway_cpu_s, $row.backend_cpu_s))
    }
    $lines.Add('')
    if ($correctness.Count -gt 0) {
        $lines.Add('## 正确性断言')
        $lines.Add('')
        $lines.Add('| 项目 | 期望 | 实际 | 结论 |')
        $lines.Add('|---|---|---|---|')
        foreach ($c in $correctness) {
            $verdict = if ($c.pass) { '通过' } else { '失败' }
            $lines.Add("| $($c.item) | $($c.expect) | $($c.actual) | $verdict |")
        }
        $lines.Add('')
    }
    $lines.Add('## 口径')
    $lines.Add('')
    $lines.Add('- payment：1 TPS = 创建报价任务 + 创建支付单 + mock 支付（PENDING→PAID 落盘）全部成功；含一次幂等重放校验（复用同一订单）。')
    $lines.Add('- lifecycle：1 TPS = 创建→支付→抢单→ARRIVED→PROCESSING→COMPLETED 共 8 个写请求全部成功；COMPLETED 与 outbox 事件同事务，结算由 Payment 异步消费。')
    $lines.Add('- race：正确性测试。每张任务必须恰好被抢到一次，其余 409；409 是预期结果，不计入错误率。')
    $lines.Add('- likes：商家点赞走 MySQL 月度事实表 + Redis 投影；通用表态走 Reaction 服务 Redis 请求路径 + MQ 绝对值投影。两者分开计数。')
    $lines.Add('- location：服务端按骑手 10s 限频，容量口径 = 骑手数 / 10s；429 是预期限频，不计入错误率。加压方式是加骑手数（-LocRiders），不是加单骑手频率。')
    $lines.Add('- coupon：1 TPS = 领券成功 + 同幂等键重放返回同一张券。限量抢领是正确性测试：成功数必须恰好等于库存，409（领完/限领）是预期结果不计错误。测试券为 LOADTEST 专用（SQL 直插），不触碰演示券。')
    $lines.Add('- couponpay：1 TPS = 领券→创建报价任务(10元)→带券支付单(折扣1元/实付9元)→mock支付→券变 USED 全部成功。另跑退款释放闭环：支付后取消任务→退款→券回 UNUSED。')
    $lines.Add('- 数据隔离：lt-* 专用账号、LOADTEST 标题任务、lt-pr-* 合成表态目标；清理仅匹配本轮时间戳，演示账号与真实点赞数不受影响。已完成任务保留为历史。')
    $lines.Add('- 本机压测会被 CPU、Windows 网络栈和客户端本身限制；要上线容量，需要把压测机和服务机拆开。')
    $lines.Add('')
    Set-Content -LiteralPath (Join-Path $runDir 'summary.md') -Value ($lines -join "`r`n") -Encoding utf8

    Write-Host ''
    Write-Host "完成。结果目录：$runDir" -ForegroundColor Green
}
finally {
    foreach ($name in @('USER_TOKENS', 'RIDER_TOKENS', 'RACE_TASK_IDS', 'MERCHANT_IDS', 'TOKEN_BUNDLE_FILE', 'LOC_REPLAY_SAMPLES', 'DURATION_SECONDS', 'LOCATION_MAX_DURATION', 'COUPON_RACE_START', 'LT_PAY_COUPON_ID', 'LT_RACE_COUPON_ID', 'PHASE', 'FLOW', 'RATE', 'TIME_UNIT', 'START_TIME', 'ITERATIONS', 'PREALLOCATED_VUS', 'MAX_VUS', 'ROUND', 'ROUND_INDEX', 'RACE_MODE', 'RACE_ATTEMPTS', 'RACE_VUS', 'RACE_EXPECTED_WINS')) {
        Remove-Item "Env:$name" -ErrorAction SilentlyContinue
    }
    if ($tokenBundlePath -and (Test-Path -LiteralPath $tokenBundlePath)) {
        Remove-Item -LiteralPath $tokenBundlePath -Force -ErrorAction SilentlyContinue
    }
    if ($gatewayProc -and -not $KeepGateway) {
        try { Stop-Process -Id $gatewayProc.Id -Force -ErrorAction SilentlyContinue; Write-Host '已停止本次启动的 Benchmark Gateway。' } catch { }
    }
    Stop-Transcript | Out-Null
}
