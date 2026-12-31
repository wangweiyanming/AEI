@echo off
rem AEI Framework one-click installer (Windows entry point).
rem Double-click this file; it just launches install.ps1 because a plain
rem .ps1 double-click is blocked by the default execution policy.
rem Kept ASCII-only: a .cmd is read with the OEM code page, and non-ASCII
rem text there can corrupt the batch parsing.
setlocal
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0install.ps1" %*
set RC=%ERRORLEVEL%
echo.
if not "%RC%"=="0" (
  echo Installation did not complete. Exit code %RC%.
  pause
)
exit /b %RC%
