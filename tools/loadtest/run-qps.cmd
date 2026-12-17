@echo off
cd /d "%~dp0"
where pwsh >nul 2>nul
if %errorlevel%==0 (
  pwsh -NoProfile -ExecutionPolicy Bypass -File "%~dp0run-qps.ps1" %*
) else (
  powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0run-qps.ps1" %*
)
if errorlevel 1 (
  echo.
  echo Benchmark did not complete. Check the error above and the latest qps results folder.
) else (
  echo.
  echo Benchmark finished. Results are in the folder above.
)
echo Press any key to close.
pause >nul
