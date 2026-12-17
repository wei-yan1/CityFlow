@echo off
cd /d "%~dp0"
where pwsh >nul 2>nul
if %errorlevel%==0 (
  pwsh -NoProfile -ExecutionPolicy Bypass -File "%~dp0run-sweep.ps1" %*
) else (
  powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0run-sweep.ps1" %*
)
if errorlevel 1 (
  echo.
  echo Sweep failed. Check the error above and the latest sweep results folder.
) else (
  echo.
  echo Sweep finished. See sweep-summary.md under docs\qa\perf\sweep-*.
)
echo Press any key to close.
pause >nul