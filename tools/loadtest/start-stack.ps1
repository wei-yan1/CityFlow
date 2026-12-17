param(
    [switch]$SkipDocker
)

$ErrorActionPreference = 'Stop'
$Root = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$workDir = Join-Path $Root '.perf-stack-work'
New-Item -ItemType Directory -Force -Path $workDir | Out-Null

$docker = 'C:\Users\MR\AppData\Local\Programs\DockerDesktop\resources\bin\docker.exe'
if (-not (Test-Path -LiteralPath $docker)) {
    $cmd = Get-Command docker -ErrorAction SilentlyContinue
    if ($cmd) { $docker = $cmd.Source }
}

function Test-Port {
    param([int]$Port)
    return [bool](Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue)
}

function Wait-Port {
    param([int]$Port, [int]$TimeoutSeconds = 60)
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if (Test-Port $Port) { return $true }
        Start-Sleep -Seconds 1
    }
    return $false
}

if (-not $SkipDocker) {
    if (-not (Test-Path -LiteralPath $docker)) {
        throw 'Docker CLI not found. Start Docker Desktop manually, then run this script again.'
    }

    $dockerReady = $false
    try {
        & $docker info --format '{{.ServerVersion}}' *> $null
        if ($LASTEXITCODE -eq 0) { $dockerReady = $true }
    }
    catch { }

    if (-not $dockerReady) {
        $desktop = 'C:\Users\MR\AppData\Local\Programs\DockerDesktop\Docker Desktop.exe'
        if (-not (Test-Path -LiteralPath $desktop)) {
            throw 'Docker Desktop not found. Start Docker Desktop manually, then run this script again.'
        }
        Write-Host 'Starting Docker Desktop...'
        Start-Process -FilePath $desktop -WorkingDirectory (Split-Path $desktop) -WindowStyle Minimized | Out-Null
        $deadline = (Get-Date).AddSeconds(90)
        while ((Get-Date) -lt $deadline) {
            & $docker info --format '{{.ServerVersion}}' *> $null
            if ($LASTEXITCODE -eq 0) { $dockerReady = $true; break }
            Start-Sleep -Seconds 3
        }
    }
    if (-not $dockerReady) { throw 'Docker Desktop did not become ready within 90 seconds.' }

    $containers = @('cityflow-mysql', 'cityflow-redis', 'cityflow-rabbitmq')
    $running = @(& $docker ps --format '{{.Names}}')
    foreach ($c in $containers) {
        if ($running -notcontains $c) {
            Write-Host "Starting container $c..."
            & $docker start $c *> $null
        }
    }

    foreach ($port in @(3307, 6380, 5673)) {
        if (-not (Wait-Port $port 60)) { throw "Infrastructure port $port did not listen." }
    }
    Write-Host 'Infrastructure ready: MySQL 3307, Redis 6380, RabbitMQ 5673.'
}

$services = @(
    @{ Name = 'identity'; Port = 8090 },
    @{ Name = 'discovery'; Port = 8092 },
    @{ Name = 'task'; Port = 8091 },
    @{ Name = 'payment'; Port = 8094 },
    @{ Name = 'promotion'; Port = 8098 },
    @{ Name = 'reaction'; Port = 8097 },
    @{ Name = 'tracking'; Port = 8095 }
)

foreach ($s in $services) {
    if (Test-Port $s.Port) { continue }
    $exe = Join-Path $Root "bin\$($s.Name).exe"
    $cfg = Join-Path $Root "app\$($s.Name)\cmd\rpc\etc\$($s.Name).yaml"
    if (-not (Test-Path -LiteralPath $exe)) { throw "Missing service binary: $exe" }
    if (-not (Test-Path -LiteralPath $cfg)) { throw "Missing service config: $cfg" }

    Write-Host "Starting $($s.Name) on $($s.Port)..."
    Start-Process -FilePath $exe `
        -ArgumentList @('-f', "`"$cfg`"") `
        -WorkingDirectory $Root `
        -RedirectStandardOutput (Join-Path $workDir "$($s.Name).out.log") `
        -RedirectStandardError (Join-Path $workDir "$($s.Name).err.log") | Out-Null

    if (-not (Wait-Port $s.Port 45)) {
        $err = Get-Content -LiteralPath (Join-Path $workDir "$($s.Name).err.log") -Tail 12 -ErrorAction SilentlyContinue
        throw "Service $($s.Name) did not listen on $($s.Port). Log: $($err -join ' / ')"
    }
}

foreach ($s in $services) {
    if (-not (Test-Port $s.Port)) {
        throw "Service $($s.Name) lost port $($s.Port) during stack startup."
    }
}

Write-Host 'CityFlow stack ready.'
