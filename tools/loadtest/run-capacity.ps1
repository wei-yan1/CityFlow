param(
    [string]$BaseUrl = 'http://127.0.0.1:18088',
    [int]$DurationSeconds = 10,
    [string[]]$Rates = @('1', '2', '4', '8', '16', '32', '64'),
    [string[]]$LocationLevels = @('100', '200', '300', '400', '500', '600'),
    [string[]]$Flows = @('payment', 'lifecycle', 'coupon', 'couponpay', 'coupon_release', 'likes'),
    [int]$RaceTasks = 20,
    [int]$RaceAttempts = 200,
    [int]$RaceCouponStock = 30,
    [int]$RaceCouponAttempts = 200,
    [int]$MaxVUs = 400,
    [switch]$PlanOnly,
    [switch]$SkipStartStack
)

$ErrorActionPreference = 'Stop'
$runner = Join-Path $PSScriptRoot 'run-write.ps1'
if (-not (Test-Path -LiteralPath $runner)) { throw "找不到测试运行器：$runner" }
& $runner -CapacityMode -BaseUrl $BaseUrl -DurationSeconds $DurationSeconds -Rates $Rates `
    -LocationLevels $LocationLevels -Flows $Flows -RaceTasks $RaceTasks -RaceAttempts $RaceAttempts `
    -RaceCouponStock $RaceCouponStock -RaceCouponAttempts $RaceCouponAttempts `
    -MaxVUs $MaxVUs -PlanOnly:$PlanOnly -SkipStartStack:$SkipStartStack
if ($PlanOnly) { return }
exit $LASTEXITCODE
