param(
    [string]$BaseUrl = 'http://127.0.0.1:18088',
    [string[]]$Rates = @('100', '250', '500', '750', '1000'),
    [int]$DurationSeconds = 10,
    [int]$PreallocatedVUs = 512,
    [int]$MaxVUs = 1024,
    [int]$MaxP99TransactionMs = 1000,
    [string]$Password = 'cityflow123'
)

$ErrorActionPreference = 'Stop'
$Root = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$K6 = Join-Path $PSScriptRoot 'bin\k6.exe'
$runnerScript = Join-Path $PSScriptRoot 'payment-arrival.js'
$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$runDir = Join-Path $Root "docs\qa\perf\payment-arrival-$stamp"
New-Item -ItemType Directory -Force -Path $runDir | Out-Null
Start-Transcript -Path (Join-Path $runDir 'console.txt') -Force | Out-Null
$gatewayProc = $null
$token = $null

function Test-Port {
    param([int]$Port)
    return [bool](Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue)
}

function Get-PortPid {
    param([int]$Port)
    $connection = Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($connection) { return [int]$connection.OwningProcess }
    return 0
}

function Get-Cpu {
    param([int[]]$ProcessIds)
    $total = 0.0
    foreach ($processId in $ProcessIds) {
        if ($processId -le 0) { continue }
        try { $total += (Get-Process -Id $processId -ErrorAction Stop).CPU } catch { }
    }
    return $total
}

function Get-Metric {
    param($Summary, [string]$Metric, [string]$Field)
    if ($null -eq $Summary -or $null -eq $Summary.metrics) { return 0.0 }
    $property = $Summary.metrics.PSObject.Properties[$Metric]
    if (-not $property -or $null -eq $property.Value) { return 0.0 }
    $value = $property.Value.PSObject.Properties[$Field]
    if ($value) { return [double]$value.Value }
    return 0.0
}

try {
    if (-not (Test-Path -LiteralPath $K6)) { throw "k6.exe not found: $K6" }
    if (-not (Test-Path -LiteralPath $runnerScript)) { throw "k6 script not found: $runnerScript" }
    if ($DurationSeconds -ne 10) { throw 'Use exactly 10 seconds per rate for this calibrated arrival profile.' }
    if ($Rates.Count -eq 1 -and $Rates[0] -match ',') {
        $Rates = @($Rates[0] -split ',' | ForEach-Object { $_.Trim() })
    }
    $parsedRates = @()
    foreach ($rateText in $Rates) {
        if ($rateText -notmatch '^\d+$' -or [int]$rateText -lt 1) { throw "Rates must be positive integers: $rateText" }
        $parsedRates += [int]$rateText
    }
    $Rates = [int[]]$parsedRates
    if ($Rates.Count -eq 0) { throw 'Rates must be positive integers.' }
    for ($i = 1; $i -lt $Rates.Count; $i++) {
        if ($Rates[$i] -le $Rates[$i - 1]) { throw 'Rates must be strictly increasing.' }
    }
    if ($PreallocatedVUs -lt 1 -or $MaxVUs -lt $PreallocatedVUs -or $MaxVUs -gt 2000) {
        throw 'VUs must satisfy 1 <= PreallocatedVUs <= MaxVUs <= 2000.'
    }
    if ($MaxP99TransactionMs -lt 1) { throw 'MaxP99TransactionMs must be positive.' }

    $baseUri = [Uri]$BaseUrl
    if ($baseUri.Host -notin @('127.0.0.1', 'localhost')) { throw 'This runner only tests localhost.' }
    $benchPort = [int]$baseUri.Port
    if ($benchPort -eq 8087) { throw 'Port 8087 is the default 100 RPS gateway; use a benchmark port such as 18088.' }

    foreach ($port in @(8090, 8091, 8094)) {
        if (-not (Test-Port $port)) { throw "Required service port $port is not listening." }
        $servicePid = Get-PortPid $port
        $process = Get-CimInstance Win32_Process -Filter "ProcessId=$servicePid"
        $expectedName = switch ($port) { 8090 { 'identity.exe' } 8091 { 'task.exe' } 8094 { 'payment.exe' } }
        if (-not $process -or [IO.Path]::GetFileName($process.ExecutablePath) -ne $expectedName) {
            throw "Port $port is not served by CityFlow $expectedName; refusing to benchmark an unknown process."
        }
    }

    if (-not (Test-Port $benchPort)) {
        $gatewayExe = Join-Path $Root 'bin\gateway.exe'
        $template = Join-Path $Root 'app\gateway\cmd\api\etc\gateway-api.yaml'
        $configPath = Join-Path $runDir "bench-gateway-$benchPort.yaml"
        if (-not (Test-Path -LiteralPath $gatewayExe)) { throw "Gateway binary not found: $gatewayExe" }
        $config = Get-Content -LiteralPath $template -Raw
        $config = $config -replace '(?m)^Port: 8087\r?$', "Port: $benchPort"
        $config = $config -replace '(?m)^MaxConns: 200\r?$', 'MaxConns: 2000'
        $config = $config -replace '(?m)^RateLimitRPS: 100\r?$', 'RateLimitRPS: 30000'
        $config = $config -replace '(?m)^RateLimitBurst: 200\r?$', 'RateLimitBurst: 60000'
        if ($config -notmatch "(?m)^Port: $benchPort\r?$") { throw 'Could not set benchmark gateway port.' }
        Set-Content -LiteralPath $configPath -Value $config -Encoding utf8
        $gatewayProc = Start-Process -FilePath $gatewayExe -ArgumentList @('-f', "`"$configPath`"") `
            -WorkingDirectory $Root -PassThru `
            -RedirectStandardOutput (Join-Path $runDir 'gateway.stdout.log') `
            -RedirectStandardError (Join-Path $runDir 'gateway.stderr.log')
        $deadline = (Get-Date).AddSeconds(60)
        while ((Get-Date) -lt $deadline -and -not (Test-Port $benchPort)) {
            if ($gatewayProc.HasExited) { throw "Benchmark gateway exited: $((Get-Content (Join-Path $runDir 'gateway.stderr.log') -Raw))" }
            Start-Sleep -Milliseconds 250
        }
        if (-not (Test-Port $benchPort)) { throw "Benchmark gateway did not listen on $benchPort." }
        Write-Host "Started isolated benchmark Gateway on $BaseUrl."
    }
    $gatewayPid = Get-PortPid $benchPort
    $taskPid = Get-PortPid 8091
    $paymentPid = Get-PortPid 8094
    $backendPids = @($taskPid, $paymentPid)

    $loginBody = @{ email = 'lt-cap-user-001@cityflow.local'; password = $Password } | ConvertTo-Json -Compress
    try {
        $login = Invoke-RestMethod -Uri "$BaseUrl/api/v1/auth/login" -Method Post `
            -ContentType 'application/json' -Body $loginBody -TimeoutSec 15
    } catch {
        throw 'Could not log in the existing load-test user lt-cap-user-001; the run stopped before load.'
    }
    if (-not $login.access_token) { throw 'Login response did not contain an access token.' }
    $token = [string]$login.access_token

    $env:BASE_URL = $BaseUrl
    $env:TOKEN = $token
    $env:RATE = '1'
    $env:DURATION = '9.999s'
    $env:STAMP = $stamp
    $env:PREALLOCATED_VUS = [string]$PreallocatedVUs
    $env:MAX_VUS = [string]$MaxVUs
    $env:MAX_P99_MS = [string]$MaxP99TransactionMs

    $rows = @()
    foreach ($rate in $Rates) {
        Write-Host "`n===== Payment closed-loop target: $rate transactions/s for 10s =====" -ForegroundColor Yellow
        $env:RATE = [string]$rate
        $summaryPath = Join-Path $runDir "payment-$rate-summary.json"
        $logPath = Join-Path $runDir "payment-$rate.log"
        $stdoutPath = Join-Path $runDir "payment-$rate.stdout.tmp"
        $stderrPath = Join-Path $runDir "payment-$rate.stderr.tmp"
        $gatewayCpu0 = Get-Cpu @($gatewayPid)
        $backendCpu0 = Get-Cpu $backendPids
        $quotedArgs = foreach ($arg in @('run', '--summary-export', $summaryPath, $runnerScript)) {
            if ($arg -match '[\s"]') { '"' + ($arg -replace '"', '\"') + '"' } else { $arg }
        }
        $k6 = Start-Process -FilePath $K6 -ArgumentList ($quotedArgs -join ' ') `
            -WorkingDirectory $PSScriptRoot -PassThru -Wait -NoNewWindow `
            -RedirectStandardOutput $stdoutPath -RedirectStandardError $stderrPath
        $log = @()
        if (Test-Path $stdoutPath) { $log += Get-Content $stdoutPath }
        if (Test-Path $stderrPath) { $log += Get-Content $stderrPath }
        $log | Set-Content -LiteralPath $logPath -Encoding utf8
        Remove-Item -LiteralPath $stdoutPath, $stderrPath -Force -ErrorAction SilentlyContinue
        $gatewayCpu1 = Get-Cpu @($gatewayPid)
        $backendCpu1 = Get-Cpu $backendPids
        if (-not (Test-Path -LiteralPath $summaryPath)) { throw "k6 summary missing at rate $rate; inspect $logPath" }
        $summary = Get-Content -LiteralPath $summaryPath -Raw | ConvertFrom-Json

        $expected = [int]$rate * $DurationSeconds
        $started = Get-Metric $summary 'payment_tx_started' 'count'
        $success = Get-Metric $summary 'payment_tx_success' 'count'
        $failed = Get-Metric $summary 'payment_tx_failed' 'count'
        $iterations = Get-Metric $summary 'iterations' 'count'
        $dropped = Get-Metric $summary 'dropped_iterations' 'count'
        $checkRate = Get-Metric $summary 'checks' 'value'
        $httpFailed = Get-Metric $summary 'http_req_failed' 'rate'
        $p99Txn = Get-Metric $summary 'payment_tx_duration' 'p(99)'
        $p99Http = Get-Metric $summary 'http_req_duration' 'p(99)'
        $httpRate = Get-Metric $summary 'http_reqs' 'rate'
        $completedTps = Get-Metric $summary 'payment_tx_success' 'rate'
        $notStarted = [math]::Max(0, $expected - $started)
        $unfinished = [math]::Max(0, $started - $success - $failed)
        $txnErrorRate = if ($started -gt 0) { $failed / $started } else { 1.0 }
        $passed = ($k6.ExitCode -eq 0) -and ($started -eq $expected) -and ($iterations -eq $expected) `
            -and ($success -eq $expected) -and ($failed -eq 0) -and ($dropped -eq 0) `
            -and ($notStarted -eq 0) -and ($unfinished -eq 0) -and ($checkRate -eq 1) -and ($httpFailed -eq 0) `
            -and ($p99Txn -le $MaxP99TransactionMs)
        $row = [pscustomobject]@{
            target_tps = $rate; expected = $expected; started = [int]$started; succeeded = [int]$success
            failed = [int]$failed; dropped = [int]$dropped; not_started = [int]$notStarted
            unfinished = [int]$unfinished; transaction_error_rate = [math]::Round($txnErrorRate, 6)
            http_error_rate = [math]::Round($httpFailed, 6); check_rate = [math]::Round($checkRate, 6)
            success_tps = [math]::Round($completedTps, 2); window_success_tps = [math]::Round($success / $DurationSeconds, 2)
            http_req_per_s = [math]::Round($httpRate, 2); p99_txn_ms = [math]::Round($p99Txn, 1)
            p99_http_ms = [math]::Round($p99Http, 1)
            gateway_cpu_s = [math]::Round($gatewayCpu1 - $gatewayCpu0, 2)
            backend_cpu_s = [math]::Round($backendCpu1 - $backendCpu0, 2)
            preallocated_vus = $PreallocatedVUs; max_vus = $MaxVUs; k6_exit_code = $k6.ExitCode
            passed = $passed; log = $logPath
        }
        $rows += $row
        Write-Host ("Payment target={0} TPS: {1}/{2} success, failed={3}, dropped={4}, unfinished={5}, completion={6:N1} TPS, P99={7}ms (limit {8}ms), HTTP errors={9:P3} -> {10}" -f `
            $rate, $success, $expected, $failed, $dropped, $unfinished, $completedTps, $p99Txn, $MaxP99TransactionMs, $httpFailed, $(if ($passed) { 'PASS' } else { 'FAIL' })) `
            -ForegroundColor $(if ($passed) { 'Green' } else { 'Red' })
        if (-not $passed) { break }
    }

    $rows | Export-Csv -LiteralPath (Join-Path $runDir 'payment-results.csv') -NoTypeInformation -Encoding utf8
    $passedRates = @($rows | Where-Object passed | ForEach-Object { [int]$_.target_tps })
    $highestPassed = if ($passedRates.Count -gt 0) { ($passedRates | Measure-Object -Maximum).Maximum } else { 0 }
    $lines = @(
        '# CityFlow Single-Flow Payment Arrival Test', '',
        "- Date: $(Get-Date -Format 'yyyy-MM-dd HH:mm:ss')",
        "- Endpoint: $BaseUrl; 10 seconds per target rate; local Gateway and services share this machine.",
        '- One transaction is task creation, payment charge, mock payment to PAID, and idempotent charge replay.',
        "- A rate passes only when every scheduled transaction starts and succeeds, checks are 100%, HTTP errors and dropped/unfinished iterations are zero, transaction P99 is at most ${MaxP99TransactionMs}ms, and k6 exits successfully.",
        '', '| Target TPS | Success/Expected | Failed | Dropped | Not started | Unfinished | Txn error | HTTP error | P99 txn/HTTP ms | Completion TPS | HTTP req/s | CPU Gateway/Task+Payment s | Pass |',
        '|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|'
    )
    foreach ($row in $rows) {
        $lines += "| $($row.target_tps) | $($row.succeeded)/$($row.expected) | $($row.failed) | $($row.dropped) | $($row.not_started) | $($row.unfinished) | $('{0:P2}' -f $row.transaction_error_rate) | $('{0:P2}' -f $row.http_error_rate) | $($row.p99_txn_ms)/$($row.p99_http_ms) | $($row.success_tps) | $($row.http_req_per_s) | $($row.gateway_cpu_s)/$($row.backend_cpu_s) | $($row.passed) |"
    }
    $lines += @('', "Highest fully passing target rate: $highestPassed TPS per closed-loop payment transaction.", 'The mock-pay provider is test-only. This is a same-machine local result, not production capacity.')
    Set-Content -LiteralPath (Join-Path $runDir 'payment-summary.md') -Value ($lines -join "`r`n") -Encoding utf8
    Write-Host "`nResult directory: $runDir"
    Write-Host "Highest fully passing payment rate: $highestPassed TPS"
    if (@($rows | Where-Object { -not $_.passed }).Count -gt 0) { exit 2 }
}
finally {
    foreach ($name in @('BASE_URL', 'TOKEN', 'RATE', 'DURATION', 'STAMP', 'PREALLOCATED_VUS', 'MAX_VUS', 'MAX_P99_MS', 'REQUEST_TIMEOUT')) {
        Remove-Item "Env:$name" -ErrorAction SilentlyContinue
    }
    if ($gatewayProc) {
        try { Stop-Process -Id $gatewayProc.Id -Force -ErrorAction SilentlyContinue } catch { }
    }
    Stop-Transcript | Out-Null
}
