<#
.SYNOPSIS
    Native Windows launcher for ARTEX Continue (with optional local PostgreSQL auto-start).

.DESCRIPTION
    Optionally starts a local portable PostgreSQL cluster if initialized and not
    yet listening, clears any stale data\.stop marker, verifies artex.exe and
    database configuration, and launches ARTEX through start.bat (guardian mode)
    or directly (-NoGuardian).

    Compatible with Windows PowerShell 5.1 and PowerShell 7+.

.PARAMETER Addr
    HTTP listen address passed to ARTEX. Default: :8787

.PARAMETER Proxy
    Traffic recording proxy address passed to ARTEX (empty string disables proxy).
    Default: 127.0.0.1:8788

.PARAMETER PgBinDir
    Path to the PostgreSQL bin directory containing pg_ctl.exe / pg_isready.exe.
    If omitted, auto-discovers .\pgsql\bin, ..\pgsql\bin, PATH, and
    C:\Program Files\PostgreSQL\*\bin.

.PARAMETER PgDataDir
    Local portable PostgreSQL data directory. Relative paths are resolved from
    the repository root. Default: .\pgdata

.PARAMETER PgPort
    PostgreSQL TCP port to check / start on. Default: 5432

.PARAMETER NoStartDb
    Skip auto-starting local portable PostgreSQL.

.PARAMETER NoGuardian
    Launch artex.exe directly in the foreground instead of using start.bat.

.EXAMPLE
    .\scripts\windows\start-win.ps1

.EXAMPLE
    .\scripts\windows\start-win.ps1 -Addr :9399 -Proxy 127.0.0.1:9499

.EXAMPLE
    .\scripts\windows\start-win.ps1 -NoStartDb -NoGuardian -Proxy ""
#>
[CmdletBinding()]
param(
    [string]$Addr = ':8787',
    [string]$Proxy = '127.0.0.1:8788',
    [string]$PgBinDir = '',
    [string]$PgDataDir = '.\pgdata',
    [int]$PgPort = 5432,
    [switch]$NoStartDb,
    [switch]$NoGuardian
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

function Write-Info {
    param([string]$Message)
    Write-Host "[*] $Message" -ForegroundColor Cyan
}

function Write-Ok {
    param([string]$Message)
    Write-Host "[+] $Message" -ForegroundColor Green
}

function Write-Warn {
    param([string]$Message)
    Write-Host "[!] $Message" -ForegroundColor Yellow
}

function Write-Fail {
    param([string]$Message)
    Write-Host "[x] $Message" -ForegroundColor Red
}

function Resolve-RepoPath {
    param(
        [string]$BaseDir,
        [string]$PathValue
    )
    if ([System.IO.Path]::IsPathRooted($PathValue)) {
        return [System.IO.Path]::GetFullPath($PathValue)
    }
    return [System.IO.Path]::GetFullPath((Join-Path $BaseDir $PathValue))
}

function Quote-WinArg {
    param([string]$Value)
    if ([string]::IsNullOrEmpty($Value)) {
        return '""'
    }
    if ($Value -notmatch '[\s"]') {
        return $Value
    }
    $escaped = [regex]::Replace($Value, '(\\*)"', '$1$1\"')
    $escaped = [regex]::Replace($escaped, '(\\+)$', '$1$1')
    return '"' + $escaped + '"'
}

function Test-IsAdministrator {
    try {
        $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
        $principal = New-Object Security.Principal.WindowsPrincipal($identity)
        return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    }
    catch {
        return $false
    }
}

function Test-TcpPort {
    param(
        [string]$HostName,
        [int]$Port,
        [int]$TimeoutMs = 1000
    )
    $client = $null
    try {
        $client = New-Object System.Net.Sockets.TcpClient
        $iar = $client.BeginConnect($HostName, $Port, $null, $null)
        $connected = $iar.AsyncWaitHandle.WaitOne($TimeoutMs, $false)
        if (-not $connected) {
            return $false
        }
        $client.EndConnect($iar)
        return $true
    }
    catch {
        return $false
    }
    finally {
        if ($null -ne $client) {
            try { $client.Close() } catch {}
        }
    }
}

function Test-PgReady {
    param(
        [string]$BinDir,
        [string]$HostName,
        [int]$Port
    )
    if (-not [string]::IsNullOrWhiteSpace($BinDir)) {
        $pgIsReady = Join-Path $BinDir 'pg_isready.exe'
        if (Test-Path -LiteralPath $pgIsReady) {
            $prevPref = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            try {
                $global:LASTEXITCODE = 0
                & $pgIsReady -h $HostName -p "$Port" -q 2>$null | Out-Null
                return ($LASTEXITCODE -eq 0)
            }
            finally {
                $ErrorActionPreference = $prevPref
            }
        }
    }
    return (Test-TcpPort -HostName $HostName -Port $Port)
}

function Wait-PgReady {
    param(
        [string]$BinDir,
        [string]$HostName,
        [int]$Port,
        [int]$TimeoutSec = 30
    )
    $deadline = (Get-Date).AddSeconds($TimeoutSec)
    while ((Get-Date) -lt $deadline) {
        if (Test-PgReady -BinDir $BinDir -HostName $HostName -Port $Port) {
            return $true
        }
        Start-Sleep -Milliseconds 500
    }
    return $false
}

function Find-PgBinDir {
    param(
        [string]$ExplicitDir,
        [string]$RepoRoot
    )
    if (-not [string]::IsNullOrWhiteSpace($ExplicitDir)) {
        $resolved = Resolve-RepoPath -BaseDir $RepoRoot -PathValue $ExplicitDir
        if (-not (Test-Path -LiteralPath (Join-Path $resolved 'pg_ctl.exe'))) {
            throw "pg_ctl.exe not found in specified -PgBinDir: $resolved"
        }
        return $resolved
    }

    $candidates = New-Object System.Collections.Generic.List[string]
    $candidates.Add((Join-Path (Join-Path $RepoRoot 'pgsql') 'bin'))

    $parentDir = Split-Path -Parent $RepoRoot
    if (-not [string]::IsNullOrWhiteSpace($parentDir)) {
        $candidates.Add((Join-Path (Join-Path $parentDir 'pgsql') 'bin'))
    }

    foreach ($dir in $candidates) {
        if (Test-Path -LiteralPath (Join-Path $dir 'pg_ctl.exe')) {
            return [System.IO.Path]::GetFullPath($dir)
        }
    }

    $cmd = Get-Command pg_ctl.exe -ErrorAction SilentlyContinue
    if ($null -ne $cmd -and -not [string]::IsNullOrWhiteSpace($cmd.Source)) {
        return (Split-Path -Parent $cmd.Source)
    }

    $progBases = @(
        'C:\Program Files\PostgreSQL',
        'C:\Program Files (x86)\PostgreSQL'
    )
    foreach ($base in $progBases) {
        if (Test-Path -LiteralPath $base -PathType Container) {
            $verDirs = Get-ChildItem -LiteralPath $base -Directory -ErrorAction SilentlyContinue |
                Sort-Object -Descending -Property {
                    $num = 0
                    if ([int]::TryParse($_.Name, [ref]$num)) { return $num }
                    return -1
                }, Name
            foreach ($vd in $verDirs) {
                $binPath = Join-Path $vd.FullName 'bin'
                if (Test-Path -LiteralPath (Join-Path $binPath 'pg_ctl.exe')) {
                    return $binPath
                }
            }
        }
    }

    return ''
}

function Format-DisplayUrl {
    param([string]$ListenAddr)
    $a = $ListenAddr.Trim()
    if ($a.StartsWith(':')) {
        return "http://localhost$a"
    }
    if ($a.StartsWith('0.0.0.0:')) {
        return 'http://localhost:' + $a.Substring(8)
    }
    if ($a.StartsWith('[::]:')) {
        return 'http://localhost:' + $a.Substring(5)
    }
    if ($a -match '^https?://') {
        return $a
    }
    return "http://$a"
}

try {
    if ($PgPort -lt 1 -or $PgPort -gt 65535) {
        throw "Invalid -PgPort '$PgPort': must be between 1 and 65535."
    }

    $RepoRoot = [System.IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..'))
    $resolvedPgDataDir = Resolve-RepoPath -BaseDir $RepoRoot -PathValue $PgDataDir
    $artexExe = Join-Path $RepoRoot 'artex.exe'
    $startBat = Join-Path $RepoRoot 'start.bat'
    $configPath = Join-Path $RepoRoot 'config.json'
    $stopMarker = Join-Path (Join-Path $RepoRoot 'data') '.stop'

    # 1. Auto-start local portable PostgreSQL when initialized and not listening
    if (-not $NoStartDb) {
        $pgVersionFile = Join-Path $resolvedPgDataDir 'PG_VERSION'
        if (Test-Path -LiteralPath $pgVersionFile) {
            $pgBin = Find-PgBinDir -ExplicitDir $PgBinDir -RepoRoot $RepoRoot
            if (Test-PgReady -BinDir $pgBin -HostName '127.0.0.1' -Port $PgPort) {
                Write-Ok "PostgreSQL is already running on 127.0.0.1:$PgPort."
            }
            else {
                if ([string]::IsNullOrWhiteSpace($pgBin)) {
                    throw "Found PostgreSQL data directory '$resolvedPgDataDir', but pg_ctl.exe was not found. Pass -PgBinDir or extract portable PG to .\pgsql\."
                }
                if (Test-IsAdministrator) {
                    Write-Warn 'Current shell is elevated (Administrator). PostgreSQL on Windows normally refuses Administrator privileges.'
                }

                $pgCtl = Join-Path $pgBin 'pg_ctl.exe'
                $pgLog = Join-Path $resolvedPgDataDir 'postgres.log'
                $argParts = @(
                    'start',
                    '-D', (Quote-WinArg $resolvedPgDataDir),
                    '-l', (Quote-WinArg $pgLog),
                    '-o', (Quote-WinArg "-p $PgPort"),
                    '-w'
                )
                Write-Info "Starting local PostgreSQL on 127.0.0.1:$PgPort (data: $resolvedPgDataDir)..."
                $proc = Start-Process -FilePath $pgCtl -ArgumentList ($argParts -join ' ') -NoNewWindow -Wait -PassThru
                if ($proc.ExitCode -ne 0) {
                    throw "pg_ctl.exe start exited with code $($proc.ExitCode). Inspect log: $pgLog"
                }
                if (-not (Wait-PgReady -BinDir $pgBin -HostName '127.0.0.1' -Port $PgPort -TimeoutSec 30)) {
                    throw "PostgreSQL did not become ready on 127.0.0.1:$PgPort within 30s."
                }
                Write-Ok "PostgreSQL is ready on 127.0.0.1:$PgPort."
            }
        }
        else {
            if (Test-TcpPort -HostName '127.0.0.1' -Port $PgPort) {
                Write-Ok "Detected running PostgreSQL on 127.0.0.1:$PgPort."
            }
            else {
                Write-Warn "No local PostgreSQL cluster at '$resolvedPgDataDir' and 127.0.0.1:$PgPort is not listening (continuing in case config.json / ARTEX_PG_DSN points elsewhere)."
            }
        }
    }

    # 2. Remove stale guardian stop marker
    if (Test-Path -LiteralPath $stopMarker) {
        Remove-Item -LiteralPath $stopMarker -Force
        Write-Info "Removed stale stop marker: $stopMarker"
    }

    # 3. Verify artex.exe and configuration exist
    if (-not (Test-Path -LiteralPath $artexExe)) {
        throw "Cannot find $artexExe. Run .\scripts\windows\install-win.ps1 first to build ARTEX."
    }

    $hasConfig = Test-Path -LiteralPath $configPath
    $hasEnvDsn = -not [string]::IsNullOrWhiteSpace($env:ARTEX_PG_DSN)
    $hasEnvCfg = (-not [string]::IsNullOrWhiteSpace($env:ARTEX_CONFIG)) -and (Test-Path -LiteralPath $env:ARTEX_CONFIG)
    if (-not ($hasConfig -or $hasEnvDsn -or $hasEnvCfg)) {
        throw "Cannot find $configPath (and neither ARTEX_PG_DSN nor ARTEX_CONFIG is set). Run .\scripts\windows\install-win.ps1 or copy config.example.json to config.json."
    }

    # 4. Build ARTEX CLI arguments (use -proxy= when empty so cmd.exe / PS 5.1 never drop empty args)
    $launchArgs = New-Object System.Collections.Generic.List[string]
    $launchArgs.Add('-addr')
    $launchArgs.Add($Addr)
    if ([string]::IsNullOrEmpty($Proxy)) {
        $launchArgs.Add('-proxy=')
    }
    else {
        $launchArgs.Add('-proxy')
        $launchArgs.Add($Proxy)
    }

    $displayUrl = Format-DisplayUrl -ListenAddr $Addr
    Write-Info "Web UI : $displayUrl"
    if ([string]::IsNullOrEmpty($Proxy)) {
        Write-Info 'Proxy  : disabled'
    }
    else {
        Write-Info "Proxy  : $Proxy"
    }

    Push-Location $RepoRoot
    try {
        $prevPref = $ErrorActionPreference
        $ErrorActionPreference = 'Continue'
        try {
            $global:LASTEXITCODE = 0
            if ($NoGuardian) {
                Write-Info "Launching artex.exe directly (-NoGuardian)..."
                & $artexExe @($launchArgs.ToArray())
            }
            else {
                if (-not (Test-Path -LiteralPath $startBat)) {
                    throw "Cannot find $startBat. Re-run with -NoGuardian or restore start.bat."
                }
                Write-Info "Launching ARTEX via guardian supervisor (start.bat)..."
                & $startBat @($launchArgs.ToArray())
            }
            $exitCode = $LASTEXITCODE
        }
        finally {
            $ErrorActionPreference = $prevPref
        }
    }
    finally {
        Pop-Location
    }

    exit $exitCode
}
catch {
    Write-Fail $_.Exception.Message
    exit 1
}
