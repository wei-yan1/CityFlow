@echo off
cd /d "%~dp0"
where pwsh >nul 2>nul
if %errorlevel%==0 (
  pwsh -NoProfile -ExecutionPolicy Bypass -File "%~dp0run-write.ps1" %*
) else (
  powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0run-write.ps1" %*
)
if errorlevel 1 (
  echo.
  echo Write-path benchmark failed. Check the error above and the latest results folder.
) else (
  echo.
  echo Write-path benchmark finished.
)
echo Press any key to close.
pause >nul