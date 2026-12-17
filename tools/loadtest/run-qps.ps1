param(
    [string]$BaseUrl = 'http://127.0.0.1:18088',
    [int]$DurationSeconds = 10,
    [int]$Concurrency = 150,
    [int]$WarmupSeconds = 3,
    [int]$BusinessVUs = 75,
    [string]$Password = 'cityflow123',
    [switch]$SkipBusiness,
    [switch]$SkipStartStack,
    [switch]$KeepGateway
)

$ErrorActionPreference = 'Stop'
$Root = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$Hey = Join-Path $PSScriptRoot 'bin\hey.exe'
$K6 = Join-Path $PSScriptRoot 'bin\k6.exe'

if (-not (Test-Path -LiteralPath $Hey)) {
    throw "找不到 hey.exe：$Hey"
}

$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$runDir = Join-Path $Root "docs\qa\perf\qps-$stamp"
New-Item -ItemType Directory -Force -Path $runDir | Out-Null
$rawDir = Join-Path $runDir 'raw'
New-Item -ItemType Directory -Force -Path $rawDir | Out-Null
$shotDir = Join-Path $runDir 'screenshots'
New-Item -ItemType Directory -Force -Path $shotDir | Out-Null

Start-Transcript -Path (Join-Path $runDir 'console.txt') -Force | Out-Null

$gatewayProc = $null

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

function Login-Token {
    param([string]$Email)
    $body = @{ email = $Email; password = $Password } | ConvertTo-Json -Compress
    $resp = Invoke-RestMethod -Uri "$BaseUrl/api/v1/auth/login" -Method Post -ContentType 'application/json' -Body $body -TimeoutSec 10
    if (-not $resp.access_token) { throw "登录失败，响应里没有 access_token：$Email" }
    return [string]$resp.access_token
}

function Match-Number {
    param([string]$Text, [string]$Pattern)
    if ($Text -match $Pattern) { return [double]$matches[1] }
    return 0.0
}

function Get-MetricNumber {
    param($Metric, [string]$Name)
    if ($null -eq $Metric) { return 0.0 }
    $prop = $Metric.PSObject.Properties | Where-Object { $_.Name -eq $Name } | Select-Object -First 1
    if ($prop) { return [double]$prop.Value }
    if ($Metric.values) {
        $prop = $Metric.values.PSObject.Properties | Where-Object { $_.Name -eq $Name } | Select-Object -First 1
        if ($prop) { return [double]$prop.Value }
    }
    return 0.0
}

function Invoke-Hey {
    param(
        [string[]]$Arguments,
        [string]$OutputFile,
        [string]$ErrorFile
    )
    $quoted = @()
    foreach ($a in $Arguments) {
        if ($a -match '[ \t"]') {
            $quoted += '"' + ($a -replace '"', '\"') + '"'
        }
        else {
            $quoted += $a
        }
    }
    $argLine = $quoted -join ' '
    $proc = Start-Process -FilePath $Hey -ArgumentList $argLine -NoNewWindow -Wait -PassThru `
        -RedirectStandardOutput $OutputFile -RedirectStandardError $ErrorFile
    $text = ''
    if (Test-Path -LiteralPath $OutputFile) {
        $text = (Get-Content -LiteralPath $OutputFile -Raw -ErrorAction SilentlyContinue)
    }
    return [pscustomobject]@{
        Text = [string]$text
        ExitCode = [int]$proc.ExitCode
    }
}

Write-Host ""
Write-Host "CityFlow QPS 一键压测" -ForegroundColor Cyan
Write-Host "项目根：$Root"
Write-Host "结果目录：$runDir"
Write-Host "参数：duration=${DurationSeconds}s concurrency=$Concurrency warmup=${WarmupSeconds}s business_vus=$BusinessVUs"
Write-Host ""

try {
    # 1. 检查基础服务。缺端口时自动拉起 Docker 依赖和 gRPC 服务。
    $requiredPorts = @(8090, 8091, 8092, 8093, 8094, 8095, 8097, 8098)
    $missingPorts = @($requiredPorts | Where-Object { -not (Test-Port $_) })
    if ($missingPorts.Count -gt 0 -and -not $SkipStartStack) {
        Write-Host "检测到未启动端口：$($missingPorts -join ', ')，正在拉起 CityFlow stack..." -ForegroundColor Yellow
        $starter = Join-Path $PSScriptRoot 'start-stack.ps1'
        if (-not (Test-Path -LiteralPath $starter)) { throw "找不到启动脚本：$starter" }
        & $starter
        $missingPorts = @($requiredPorts | Where-Object { -not (Test-Port $_) })
    }

    foreach ($port in $requiredPorts) {
        if (-not (Test-Port $port)) {
            throw "基础服务端口 $port 没有监听。请先启动 Identity/Task/Discovery/Payment/Promotion/Tracking/Reaction，再运行本脚本。"
        }
    }

    $baseUri = [Uri]$BaseUrl
    if ($baseUri.Host -notin @('127.0.0.1', 'localhost')) {
        throw "当前脚本只负责本机压测，BaseUrl 必须是 127.0.0.1 或 localhost。"
    }
    $benchPort = [int]$baseUri.Port
    if ($benchPort -eq 8087) {
        throw "8087 是默认限流口（100 RPS），不能用来测容量。请用默认 18088，或另传一个未被占用的端口。"
    }

    if (-not (Test-Port $benchPort)) {
        $gatewayExe = Join-Path $Root 'bin\gateway.exe'
        $template = Join-Path $Root 'app\gateway\cmd\api\etc\gateway-api.yaml'
        if (-not (Test-Path -LiteralPath $gatewayExe)) { throw "找不到 Gateway：$gatewayExe" }
        if (-not (Test-Path -LiteralPath $template)) { throw "找不到 Gateway 模板：$template" }

        $configPath = Join-Path $runDir "bench-gateway-$benchPort.yaml"
        $cfg = Get-Content -LiteralPath $template -Raw
        $cfg = $cfg -replace '(?m)^Port: 8087\r?$', "Port: $benchPort"
        $cfg = $cfg -replace '(?m)^MaxConns: 200\r?$', 'MaxConns: 2000'
        $cfg = $cfg -replace '(?m)^RateLimitRPS: 100\r?$', 'RateLimitRPS: 30000'
        $cfg = $cfg -replace '(?m)^RateLimitBurst: 200\r?$', 'RateLimitBurst: 60000'
        if ($cfg -notmatch "(?m)^Port: $benchPort\r?$") { throw "Gateway 模板端口替换失败，请检查 $template 的 Port 行。" }

        # 站内收件箱在 Task 内：如果本机额外起了 8101/8102 的 Task 实例，把它们并入
        # TaskRPC endpoints，复现“3 个实例”的横向扩展口径。额外实例建议用空
        # CITYFLOW_MQ_URL 启动，免得同一份 outbox 被多个 relay 重复发布。
        $taskPorts = @(8091)
        foreach ($port in @(8101, 8102)) {
            if (Test-Port $port) { $taskPorts += $port }
        }
        if ($taskPorts.Count -gt 1) {
            $taskBlock = ($taskPorts | ForEach-Object { "    - 127.0.0.1:$_" }) -join "`r`n"
            $cfg = $cfg.Replace("    - 127.0.0.1:8091", $taskBlock)
        }
        Set-Content -LiteralPath $configPath -Value $cfg -Encoding utf8

        $gatewayOut = Join-Path $runDir 'gateway.stdout.log'
        $gatewayErr = Join-Path $runDir 'gateway.stderr.log'
        $gatewayProc = Start-Process -FilePath $gatewayExe `
            -ArgumentList @('-f', "`"$configPath`"") `
            -WorkingDirectory $Root `
            -RedirectStandardOutput $gatewayOut `
            -RedirectStandardError $gatewayErr `
            -PassThru

        $deadline = (Get-Date).AddSeconds(60)
        while ((Get-Date) -lt $deadline) {
            if ($gatewayProc.HasExited) {
                $tail = (Get-Content -LiteralPath $gatewayErr -Tail 20 -ErrorAction SilentlyContinue) -join "`n"
                throw "Benchmark Gateway 启动失败，退出码 $($gatewayProc.ExitCode)。日志：`n$tail"
            }
            if (Test-Port $benchPort) { break }
            Start-Sleep -Milliseconds 500
        }
        if (-not (Test-Port $benchPort)) { throw "Benchmark Gateway 60 秒内没有监听 $benchPort。" }
        Write-Host "已启动独立 Benchmark Gateway：$BaseUrl（PID $($gatewayProc.Id)，限流 30000 RPS）"
    }
    else {
        Write-Host "使用已运行的 $BaseUrl（PID $(Get-PortPid $benchPort)）。请确认它不是 100 RPS 的默认限流口。"
    }

    $gatewayPid = Get-PortPid $benchPort
    $discoveryPid = Get-PortPid 8092
    $identityPid = Get-PortPid 8090
    $taskPids = @()
    foreach ($port in @(8091, 8101, 8102)) {
        $procId = Get-PortPid $port
        if ($procId -gt 0) { $taskPids += $procId }
    }

    # 2. 登录。登录只用于取 token，不压登录接口；token 不写进结果文件。
    $userToken = $null
    $deadline = (Get-Date).AddSeconds(30)
    while ((Get-Date) -lt $deadline) {
        try {
            $userToken = Login-Token 'user@cityflow.local'
            break
        }
        catch {
            Start-Sleep -Seconds 1
        }
    }
    if (-not $userToken) { throw "30 秒内登录失败；请检查 Gateway、Identity 和演示账号。" }

    $riderToken = Login-Token 'rider@cityflow.local'
    $merchantToken = Login-Token 'merchant@cityflow.local'
    Write-Host "登录成功：user / rider / merchant"

    $userHeaders = @{ Authorization = "Bearer $userToken" }
    $riderHeaders = @{ Authorization = "Bearer $riderToken" }
    $merchantHeaders = @{ Authorization = "Bearer $merchantToken" }

    # 找一个已完成且绑定骑手的任务，供任务详情/骑手/支付链路复用。
    $taskList = Invoke-RestMethod -Uri "$BaseUrl/api/v1/tasks?status=COMPLETED&limit=20" -Headers $userHeaders -TimeoutSec 10
    $task = $taskList.data | Where-Object { $_.worker_id } | Select-Object -First 1
    if (-not $task) { $task = $taskList.data | Select-Object -First 1 }
    if (-not $task) { throw "没有可用任务，请先跑一遍演示数据/完成一条任务。" }
    $taskId = [string]$task.id
    $taskHasRider = [bool]$task.worker_id
    Write-Host "任务：$taskId（状态 $($task.status)，绑定骑手=$taskHasRider）"

    # 3. 场景。Gateway 层用 /healthz（只测接入层本地处理），核心接口层按业务分别打。
    # Keep the gateway-only run substantial on a local machine: target 100k
    # requests per configured second, while recording actual achieved QPS.
    $gatewayRequestCount = [Math]::Max(100000, $DurationSeconds * 100000)
    $scenarios = @(
        [pscustomobject]@{ Layer = 'gateway'; Name = 'gateway_healthz'; Path = '/healthz'; Token = ''; Backend = 'none'; Count = $gatewayRequestCount },
        [pscustomobject]@{ Layer = 'core'; Name = 'tasks_list'; Path = '/api/v1/tasks?status=COMPLETED&limit=1'; Token = $userToken; Backend = 'task' },
        [pscustomobject]@{ Layer = 'core'; Name = 'task_detail'; Path = "/api/v1/tasks/$taskId"; Token = $userToken; Backend = 'task' },
        [pscustomobject]@{ Layer = 'core'; Name = 'task_payment'; Path = "/api/v1/tasks/$taskId/payment"; Token = $userToken; Backend = 'task' },
        [pscustomobject]@{ Layer = 'core'; Name = 'rider_me'; Path = '/api/v1/riders/me'; Token = $riderToken; Backend = 'task' },
        [pscustomobject]@{ Layer = 'core'; Name = 'merchant_me'; Path = '/api/v1/merchants/me'; Token = $merchantToken; Backend = 'discovery' },
        [pscustomobject]@{ Layer = 'core'; Name = 'notifications_unread'; Path = '/api/v1/notifications/unread'; Token = $userToken; Backend = 'task' },
        [pscustomobject]@{ Layer = 'core'; Name = 'rider_settlements'; Path = '/api/v1/riders/me/settlements'; Token = $riderToken; Backend = 'task' },
        [pscustomobject]@{ Layer = 'core'; Name = 'coupons_mine'; Path = '/api/v1/coupons/mine'; Token = $userToken; Backend = 'promotion' }
    )
    if ($taskHasRider) {
        $scenarios = @($scenarios[0..2]) + [pscustomobject]@{ Layer = 'core'; Name = 'task_rider'; Path = "/api/v1/tasks/$taskId/rider"; Token = $userToken; Backend = 'task' } + @($scenarios[3..($scenarios.Count - 1)])
    }

    $rows = @()
    Write-Host ""
    Write-Host ("{0,-8} {1,-22} {2,10} {3,8} {4,8} {5,8} {6,7} {7,9}" -f '层级', '场景', 'QPS', 'P95ms', 'P99ms', '2xx', '错误', '字节/请求')
    Write-Host ('-' * 92)

    foreach ($s in $scenarios) {
        $headerArgs = @()
        if ($s.Token) {
            $headerArgs = @('-H', "Authorization: Bearer $($s.Token)")
        }
        $warmupC = [math]::Max(10, [int]($Concurrency / 2))

        $preflightSize = 0
        try {
            $preflightHeaders = @{}
            if ($s.Token) { $preflightHeaders = @{ Authorization = "Bearer $($s.Token)" } }
            $preflight = Invoke-WebRequest -Uri "$BaseUrl$($s.Path)" -Headers $preflightHeaders -TimeoutSec 10 -UseBasicParsing
            $preflightSize = [int]$preflight.RawContentLength
        }
        catch { }

        if ($WarmupSeconds -gt 0) {
            $heyArgs = @('-z', "${WarmupSeconds}s", '-c', "$warmupC", '-t', '10') + $headerArgs + @("$BaseUrl$($s.Path)")
            Invoke-Hey -Arguments $heyArgs -OutputFile (Join-Path $rawDir '_warmup.txt') -ErrorFile (Join-Path $rawDir '_warmup.err') | Out-Null
        }

        $backendIds = switch ($s.Backend) {
            'task' { @($taskPids) }
            'discovery' { @($discoveryPid) }
            'identity' { @($identityPid) }
            default { @() }
        }

        $gw0 = Get-Cpu @($gatewayPid)
        $be0 = Get-Cpu $backendIds
        $rawFile = Join-Path $rawDir ("{0}-{1}s.txt" -f $s.Name, $DurationSeconds)
        $countProp = $s.PSObject.Properties['Count']
        $durationArgs = if ($countProp -and $countProp.Value) { @('-n', [string]$countProp.Value) } else { @('-z', "${DurationSeconds}s") }
        $heyArgs = $durationArgs + @('-c', "$Concurrency", '-t', '10') + $headerArgs + @("$BaseUrl$($s.Path)")
        $heyResult = Invoke-Hey -Arguments $heyArgs -OutputFile $rawFile -ErrorFile "$rawFile.err"
        $output = $heyResult.Text -split "`r?`n"
        if ($heyResult.ExitCode -ne 0) {
            $errText = Get-Content -LiteralPath "$rawFile.err" -Raw -ErrorAction SilentlyContinue
            Write-Host "hey 退出码 $($heyResult.ExitCode)：$errText" -ForegroundColor Yellow
        }
        $gw1 = Get-Cpu @($gatewayPid)
        $be1 = Get-Cpu $backendIds

        $text = $output -join "`n"
        $qps = Match-Number $text 'Requests/sec:\s*([0-9.]+)'
        $avg = Match-Number $text 'Average:\s*([0-9.]+)\s*secs'
        $p95s = Match-Number $text '(?m)^\s*95(?:%%|%)\s+in\s+([0-9.]+)\s+secs'
        $p99s = Match-Number $text '(?m)^\s*99(?:%%|%)\s+in\s+([0-9.]+)\s+secs'
        $size = Match-Number $text 'Size/request:\s*([0-9.]+)\s*bytes'
        if ($size -le 0 -and $preflightSize -gt 0) { $size = $preflightSize }
        $ok = Match-Number $text '(?m)^\s*\[200\]\s+([0-9.]+)\s+responses'
        $errors = 0.0
        foreach ($m in [regex]::Matches($text, '(?m)^\s*\[(\d{3})\]\s+([0-9]+)\s+responses')) {
            if ($m.Groups[1].Value -ne '200') { $errors += [double]$m.Groups[2].Value }
        }

        $row = [pscustomobject]@{
            layer = $s.Layer
            scenario = $s.Name
            qps = [math]::Round($qps, 1)
            p95_ms = [math]::Round($p95s * 1000, 1)
            p99_ms = [math]::Round($p99s * 1000, 1)
            avg_ms = [math]::Round($avg * 1000, 1)
            http_200 = [int]$ok
            errors = [int]$errors
            size_bytes = [int]$size
            bytes_per_sec_mb = [math]::Round(($size * $qps) / 1MB, 2)
            gateway_cpu_s = [math]::Round($gw1 - $gw0, 1)
            backend_cpu_s = [math]::Round($be1 - $be0, 1)
            backend = $s.Backend
            raw = Split-Path $rawFile -Leaf
        }
        $rows += $row

        Write-Host ("{0,-8} {1,-22} {2,10:N1} {3,8:N1} {4,8:N1} {5,8:N0} {6,7:N0} {7,9:N0}" -f `
            $row.layer, $row.scenario, $row.qps, $row.p95_ms, $row.p99_ms, $row.http_200, $row.errors, $row.size_bytes)
    }

    $csvPath = Join-Path $runDir 'results.csv'
    $rows | Export-Csv -LiteralPath $csvPath -NoTypeInformation -Encoding utf8

    # 4. 只读业务链吞吐：k6 串联五个查询，五步全成功记一次成功链路。
    $business = $null
    if (-not $SkipBusiness) {
        if (-not (Test-Path -LiteralPath $K6)) {
            Write-Host "未找到 k6，跳过只读业务链。" -ForegroundColor Yellow
        }
        else {
            $flow = Join-Path $PSScriptRoot 'business-flow.js'
            if (-not (Test-Path -LiteralPath $flow)) { throw "找不到业务链路脚本：$flow" }

            $env:BASE_URL = $BaseUrl
            $env:TOKEN = $userToken
            $env:TASK_ID = $taskId
            $env:DURATION = "${DurationSeconds}s"
            $env:VUS = [string]$BusinessVUs
            $summaryPath = Join-Path $runDir 'business-summary.json'
            $businessLog = Join-Path $runDir 'business.log'

            Write-Host ""
            Write-Host "开始只读业务链：${DurationSeconds}s，VUs=$BusinessVUs" -ForegroundColor Cyan
            $k6Output = & $K6 run --summary-export $summaryPath $flow 2>&1
            $k6Output | Set-Content -LiteralPath $businessLog -Encoding utf8
            $k6Exit = $LASTEXITCODE

            if (Test-Path -LiteralPath $summaryPath) {
                $summaryRaw = Get-Content -LiteralPath $summaryPath -Raw
                $summary = $summaryRaw | ConvertFrom-Json

                # k6 的 setup_data 可能带 token，落盘前必须去掉。
                if ($summary.setup_data -and $summary.setup_data.PSObject.Properties['token']) {
                    $summary.setup_data.token = ''
                    $summary | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath $summaryPath -Encoding utf8
                }

                $txRate = Get-MetricNumber $summary.metrics.business_chain_success 'rate'
                $httpRate = Get-MetricNumber $summary.metrics.http_reqs 'rate'
                $p99 = Get-MetricNumber $summary.metrics.http_req_duration 'p(99)'
                $checkRate = Get-MetricNumber $summary.metrics.checks 'value'

                $business = [pscustomobject]@{
                    layer = 'business'
                    scenario = 'completed_task_read_chain'
                    qps = [math]::Round($txRate, 1)
                    p95_ms = 0
                    p99_ms = [math]::Round($p99, 1)
                    avg_ms = 0
                    http_200 = 0
                    errors = 0
                    size_bytes = 0
                    bytes_per_sec_mb = 0
                    gateway_cpu_s = 0
                    backend_cpu_s = 0
                    backend = 'task+payment'
                    raw = 'business-summary.json'
                    http_req_rate = [math]::Round($httpRate, 1)
                    check_rate = [math]::Round($checkRate, 4)
                    exit_code = $k6Exit
                }
                $business | Export-Csv -LiteralPath (Join-Path $runDir 'business.csv') -NoTypeInformation -Encoding utf8
                Write-Host ("只读业务链：{0:N1} chain/s；HTTP 请求 {1:N1} req/s；P99 {2:N1} ms；检查通过率 {3:P2}" -f `
                    $business.qps, $business.http_req_rate, $business.p99_ms, $business.check_rate)
            }
            else {
                Write-Host "k6 没有生成 summary，只读业务链未采集。exit=$k6Exit，详见 business.log" -ForegroundColor Yellow
            }
        }
    }

    # 5. 生成可截图/可归档的 summary.md。
    $summaryMd = Join-Path $runDir 'summary.md'
    $lines = New-Object System.Collections.Generic.List[string]
    $lines.Add('# CityFlow 三层性能摸底')
    $lines.Add('')
    $lines.Add("- 时间：$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss')")
    $lines.Add("- 地址：$BaseUrl")
    $lines.Add("- 参数：核心接口和业务链各 ${DurationSeconds}s，concurrency=$Concurrency，warmup=${WarmupSeconds}s；Gateway 请求数=$gatewayRequestCount（按 100k/s 目标设置，实际看 QPS）")
    $lines.Add('- 机器：本机同时运行 Gateway、gRPC 服务和压测客户端；结果是本机相对容量，不是线上上限。')
    $lines.Add('')
    $lines.Add('## 结果')
    $lines.Add('')
    $lines.Add('| 层级 | 场景 | QPS/链路每秒 | P95 ms | P99 ms | 2xx | 错误 | 响应字节 | 字节吞吐 MB/s | Gateway CPU s | 后端 CPU s |')
    $lines.Add('|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|')
    foreach ($row in $rows) {
        $lines.Add(("| {0} | {1} | {2:N1} | {3:N1} | {4:N1} | {5} | {6} | {7} | {8:N2} | {9:N1} | {10:N1} |" -f `
            $row.layer, $row.scenario, $row.qps, $row.p95_ms, $row.p99_ms, $row.http_200, $row.errors, $row.size_bytes, $row.bytes_per_sec_mb, $row.gateway_cpu_s, $row.backend_cpu_s))
    }
    if ($business) {
        $lines.Add(("| business | {0} | {1:N1} | - | {2:N1} | - | - | - | - | - | - |" -f `
            $business.scenario, $business.qps, $business.p99_ms))
        $lines.Add('')
        $lines.Add(("- 只读业务链 HTTP 吞吐：{0:N1} req/s；检查通过率：{1:P2}；k6 exit={2}" -f $business.http_req_rate, $business.check_rate, $business.exit_code))
        $lines.Add('- 只读业务链固定 5 步：任务列表 → 任务详情 → 骑手 → 支付摘要 → 通知未读；成功一轮记 1 chain/s。')
    }
    $lines.Add('')
    $lines.Add('## 口径')
    $lines.Add('')
    $lines.Add('- Gateway QPS 用 `/healthz`，只经过 Gateway 本地处理，不经过 gRPC、MySQL、Redis，用来判断接入层是否先饱和。')
    $lines.Add('- 核心接口 QPS 是单接口极限，响应体大小不同，不能只拿 QPS 横比；同时看字节吞吐和 P99。')
    $lines.Add('- 只读业务链吞吐是五个查询串联后的成功轮次，不代表下单或真实支付写入；它用于观察多个服务组合后的读取体验。')
    $lines.Add('- 本机压测会被 CPU、Windows 网络栈和客户端本身限制；要上线容量，需要把压测机和服务机拆开。')
    $lines.Add('')
    $lines.Add('## 截图')
    $lines.Add('')
    $lines.Add('1. 保持当前 PowerShell 窗口，按 `Win+Shift+S`，框选上面的结果表和结论，保存到本目录的 `screenshots` 子目录。')
    $lines.Add('2. 或按 `Alt+PrtScn` 截当前窗口，再粘贴到画图/微信保存。')
    $lines.Add('3. 不要截 `.env`、token 文件或带 `Authorization` 的终端历史；本脚本不会把 token 写进 CSV/summary。')
    $lines.Add('4. 原始 `hey` 输出在 `raw\`，CSV 在 `results.csv`，业务摘要在 `business-summary.json`。')
    $lines.Add('')
    Set-Content -LiteralPath $summaryMd -Value ($lines -join "`r`n") -Encoding utf8

    Write-Host ""
    Write-Host "完成。结果目录：$runDir" -ForegroundColor Green
    Write-Host "CSV：$csvPath"
    Write-Host "汇总：$summaryMd"
    Write-Host "原始输出：$rawDir"
}
finally {
    if ($gatewayProc -and -not $KeepGateway) {
        try {
            Stop-Process -Id $gatewayProc.Id -Force -ErrorAction SilentlyContinue
            Write-Host "已停止本次启动的 Benchmark Gateway（PID $($gatewayProc.Id)）。"
        }
        catch { }
    }
    elseif ($gatewayProc -and $KeepGateway) {
        Write-Host "保留 Benchmark Gateway：$BaseUrl（PID $($gatewayProc.Id)）"
    }
    Stop-Transcript | Out-Null
}
