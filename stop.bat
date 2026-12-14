@echo off
chcp 65001 >nul 2>&1
setlocal

set "SCRIPT=%~dp0scripts\windows\stop-win.ps1"
if not exist "%SCRIPT%" goto :missing_script

powershell -NoProfile -ExecutionPolicy Bypass -File "%SCRIPT%" %*
exit /b %ERRORLEVEL%

:missing_script
echo [artex] Error: cannot find "%SCRIPT%". 1>&2
exit /b 1
