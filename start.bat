@echo off
rem Switch console to UTF-8 so Chinese status messages render cleanly on GBK terminals.
chcp 65001 >nul 2>&1
rem ARTEX supervisor launcher (Windows)
rem
rem Usage:
rem   start.bat                              run in foreground with default ports (-addr :8787 -proxy 127.0.0.1:8788)
rem   start.bat -addr :9399 -proxy 127.0.0.1:9499
rem                                          extra args are forwarded straight through to artex.exe
rem   start.bat -addr :8787 -proxy=          disable the traffic recording proxy
rem
rem Exit code protocol (must stay aligned with cmd/artex/main.go and selfupdate):
rem   0      normal stop              -> exit supervisor loop
rem   75     restart requested        -> relaunch immediately (in-app update / rollback)
rem   74     permanent startup error  -> exit loop without relaunching (port busy, invalid addr, bad DB config)
rem                                      exception: while artex.upgrade.json exists, retry up to 5 times for rollback
rem   other  unexpected crash         -> relaunch with exponential backoff (1s -> 2s -> 4s ... max 60s)
rem
rem Operator stop switch:
rem   If <script dir>\data\.stop exists, the supervisor exits cleanly without relaunching.
rem   Use stop.bat (or scripts\windows\stop-win.ps1) to create data\.stop and stop artex.exe safely.
rem   Delete data\.stop (or launch via scripts\windows\start-win.ps1) to start again.
rem
rem Staged binary swap:
rem   - In-app self-update uses artex.new.exe + artex.upgrade.json (verified and swapped by Go selfupdate.Bootstrap).
rem   - Manual hot-swap: if artex.exe.new is placed next to artex.exe, this script swaps it into place before launch.

setlocal enabledelayedexpansion
cd /d "%~dp0" || goto :cd_failed

rem Do not allow implicit network npm install of ripgrep at startup; rg is still used when present in PATH.
set "NORMA_RIPGREP_NO_INSTALL=1"

set "BIN=artex.exe"
if not exist "%BIN%" if not exist "%BIN%.new" goto :missing_bin

set "STOP_MARKER=data\.stop"
if exist "%STOP_MARKER%" goto :stopped

set "DEFAULT_ADDR=:8787"
set "DEFAULT_PROXY=127.0.0.1:8788"

set "ARGS=%*"
if "%ARGS%"=="" set "ARGS=-addr %DEFAULT_ADDR% -proxy %DEFAULT_PROXY%"

rem Non-blocking port pre-check for default ports only (user-supplied args are left untouched).
if not "%ARGS%"=="-addr %DEFAULT_ADDR% -proxy %DEFAULT_PROXY%" goto :skip_port_check
netstat -ano | findstr "LISTENING" | findstr /c:":8787 " >nul 2>&1
if not errorlevel 1 call :port_busy 8787 9399 9499
netstat -ano | findstr "LISTENING" | findstr /c:":8788 " >nul 2>&1
if not errorlevel 1 call :port_busy 8788 8787 9499
:skip_port_check

set "RESTART_CODE=75"
set "STARTUP_FAIL_CODE=74"
set "MAX_DELAY=60"

rem Must match Go selfupdate.Paths.Marker (artex.exe -> artex.upgrade.json).
set "UPGRADE_MARKER=artex.upgrade.json"
set "UPGRADE_RETRY_LIMIT=5"
set /a upgrade_retries=0
set /a delay=1

:loop
rem Use top-level `if ... goto` rather than parenthesized blocks around multibyte text
rem so cmd.exe never mis-seeks UTF-8 byte offsets.
if exist "%STOP_MARKER%" goto :stopped

if not exist "%BIN%.new" goto :serve
echo [artex] 检测到待换装版本 %BIN%.new，正在切换…
if exist "%BIN%.old" del /f /q "%BIN%.old" >nul 2>&1
if exist "%BIN%" move /y "%BIN%" "%BIN%.old" >nul 2>&1
move /y "%BIN%.new" "%BIN%" >nul 2>&1
if exist "%BIN%" goto :serve
echo [artex] 换装 %BIN%.new 失败，正在恢复旧版本 %BIN%.old… 1>&2
if exist "%BIN%.old" move /y "%BIN%.old" "%BIN%" >nul 2>&1
if not exist "%BIN%" goto :missing_bin

:serve
"%BIN%" %ARGS%
set "code=!ERRORLEVEL!"
if not exist "%UPGRADE_MARKER%" set /a upgrade_retries=0

if exist "%STOP_MARKER%" goto :stopped

if "!code!"=="0" goto :normal_exit
if "!code!"=="%RESTART_CODE%" goto :restart_requested
if "!code!"=="%STARTUP_FAIL_CODE%" goto :startup_failed

echo [artex] 异常退出 ^(code=!code!^)，!delay!s 后重启 1>&2
rem timeout fails in redirected consoles; ping provides a portable N-second delay (N+1 pings).
set /a pings=!delay!+1
ping -n !pings! 127.0.0.1 >nul 2>&1
set /a delay=!delay!*2
if !delay! gtr %MAX_DELAY% set /a delay=%MAX_DELAY%
goto :loop

:normal_exit
echo [artex] 正常退出
exit /b 0

:restart_requested
echo [artex] 请求重启（应用新版本）…
set /a upgrade_retries=0
set /a delay=1
goto :loop

:startup_failed
set "retry_upgrade=0"
if exist "%UPGRADE_MARKER%" if !upgrade_retries! lss %UPGRADE_RETRY_LIMIT% set "retry_upgrade=1"
if "!retry_upgrade!"=="1" goto :upgrade_retry
echo [artex] 启动失败 ^(code=!code!^)，不再重启。请检查监听端口是否被占用、数据库配置是否正确。 1>&2
if exist "%UPGRADE_MARKER%" echo [artex] 注意：升级标记 %UPGRADE_MARKER% 仍在，重试 %UPGRADE_RETRY_LIMIT% 次后仍未回滚（标记可能损坏）。旧版本在 artex.old.exe，可人工换回。 1>&2
exit /b %STARTUP_FAIL_CODE%

:upgrade_retry
set /a upgrade_retries=!upgrade_retries!+1
echo [artex] 新版本启动失败 ^(code=!code!^)，第 !upgrade_retries!/%UPGRADE_RETRY_LIMIT% 次重试以累计回滚计数… 1>&2
set /a pings=!delay!+1
ping -n !pings! 127.0.0.1 >nul 2>&1
set /a delay=!delay!*2
if !delay! gtr %MAX_DELAY% set /a delay=%MAX_DELAY%
goto :loop

:stopped
echo [artex] 检测到停机标记 %STOP_MARKER%，按要求停机，不再重启。
echo.
echo [artex] 恢复自愈：删除 data\.stop 后重新运行 start.bat（或运行 scripts\windows\start-win.ps1）。
exit /b 0

:cd_failed
echo [artex] 无法进入脚本所在目录："%~dp0" 1>&2
echo [artex] 该路径可能不存在、无权限，或超过 Windows 长路径限制 1>&2
exit /b 1

:missing_bin
echo [artex] 找不到可执行文件 %BIN%，请先运行 scripts\windows\install-win.ps1 编译。 1>&2
exit /b 1

rem ---- subroutines ---------------------------------------------------------

:port_busy
rem Args: %1 = busy port, %2 = suggested alternate -addr port, %3 = suggested alternate -proxy port
set "busy_pid="
for /f "tokens=5" %%p in ('netstat -ano ^| findstr "LISTENING" ^| findstr /c:":%~1 "') do if not defined busy_pid set "busy_pid=%%p"
set "busy_name="
if defined busy_pid for /f "tokens=1 delims=," %%n in ('tasklist /FI "PID eq !busy_pid!" /FO CSV /NH 2^>nul') do set "busy_name=%%~n"
set "busy_info="
if defined busy_pid set "busy_info= (PID !busy_pid!)"
if defined busy_pid if defined busy_name set "busy_info= (PID !busy_pid!, !busy_name!)"
echo [artex] 警告：端口 %~1 已被占用!busy_info! 1>&2
echo [artex]       artex 会绑定失败并以退出码 74 结束（74 = 不再重启）。 1>&2
echo [artex]       换一个空闲端口，例如： 1>&2
echo [artex]         start.bat -addr :%~2 -proxy 127.0.0.1:%~3 1>&2
goto :eof
