<#
.SYNOPSIS
    Safely stops ARTEX Continue (and optionally local portable PostgreSQL) on Windows.

.DESCRIPTION
    Writes the guardian stop marker (data\.stop) so start.bat will not relaunch
    ARTEX, gracefully stops only artex.exe processes whose executable lives in
    this repository directory, removes stale PID files if present, and optionally
    stops the local portable PostgreSQL cluster with pg_ctl.exe stop -m fast.

    Compatible with Windows PowerShell 5.1 and PowerShell 7+.

.PARAMETER StopDb
    Also stop the local portable PostgreSQL cluster at -PgDataDir.

.PARAMETER PgBinDir
    Path to the PostgreSQL bin directory containing pg_ctl.exe.
    If omitted, auto-discovers .\pgsql\bin, ..\pgsql\bin, PATH, and
    C:\Program Files\PostgreSQL\*\bin.

.PARAMETER PgDataDir
    Local portable PostgreSQL data directory. Relative paths are resolved from
    the repository root. Default: .\pgdata

.PARAMETER PgPort
    PostgreSQL TCP port (used for status reporting when -StopDb is specified).
    Default: 5432

.EXAMPLE
    .\scripts\windows\stop-win.ps1

.EXAMPLE
    .\scripts\windows\stop-win.ps1 -StopDb
#>
[CmdletBinding()]
param(
    [switch]$StopDb,
    [string]$PgBinDir = '',
    [string]$PgDataDir = '.\pgdata',
    [int]$PgPort = 5432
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

function Write-Utf8NoBom {
    param(
        [string]$FilePath,
        [string]$Content
    )
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::WriteAllText($FilePath, $Content, $utf8NoBom)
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

function Get-RepoArtexProcesses {
    param([string]$RepoRoot)

    $normalizedRoot = $RepoRoot.TrimEnd('\')
    $rootPrefix = $normalizedRoot + '\'
    $expectedExe = Join-Path $normalizedRoot 'artex.exe'
    $matched = New-Object System.Collections.Generic.List[object]

    $cimProcs = @()
    try {
        $cimProcs = @(Get-CimInstance -ClassName Win32_Process -Filter "Name = 'artex.exe' OR Name = 'artex.new.exe'" -ErrorAction Stop)
    }
    catch {
        $cimProcs = @(Get-WmiObject -Class Win32_Process -Filter "Name = 'artex.exe' OR Name = 'artex.new.exe'" -ErrorAction SilentlyContinue)
    }

    foreach ($p in $cimProcs) {
        $exePath = $p.ExecutablePath
        if ([string]::IsNullOrWhiteSpace($exePath)) {
            continue
        }
        try {
            $fullExe = [System.IO.Path]::GetFullPath($exePath)
        }
        catch {
            continue
        }
        if ($fullExe.Equals($expectedExe, [System.StringComparison]::OrdinalIgnoreCase) -or
            $fullExe.StartsWith($rootPrefix, [System.StringComparison]::OrdinalIgnoreCase)) {
            $matched.Add($p)
        }
    }

    return $matched.ToArray()
}

try {
    if ($PgPort -lt 1 -or $PgPort -gt 65535) {
        throw "Invalid -PgPort '$PgPort': must be between 1 and 65535."
    }

    $RepoRoot = [System.IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..'))
    $dataDir = Join-Path $RepoRoot 'data'
    $stopMarker = Join-Path $dataDir '.stop'

    # 1. Create guardian stop marker before stopping processes
    if (-not (Test-Path -LiteralPath $dataDir)) {
        New-Item -ItemType Directory -Path $dataDir -Force | Out-Null
    }
    $stamp = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    Write-Utf8NoBom -FilePath $stopMarker -Content "stopped-by=stop-win.ps1`ntimestamp=$stamp`n"
    Write-Ok "Created guardian stop marker: $stopMarker"

    # 2. Stop only artex.exe processes belonging to this repository directory
    $targets = @(Get-RepoArtexProcesses -RepoRoot $RepoRoot)
    if ($targets.Count -eq 0) {
        Write-Info "No running artex.exe found under $RepoRoot."
    }
    else {
        foreach ($procInfo in $targets) {
            $targetPid = [int]$procInfo.ProcessId
            $targetExe = $procInfo.ExecutablePath
            Write-Info "Stopping ARTEX process (PID $targetPid, $targetExe)..."

            # Attempt graceful close first
            $prevPref = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            try {
                & taskkill.exe /PID "$targetPid" 2>$null | Out-Null
            }
            finally {
                $ErrorActionPreference = $prevPref
            }

            $stopped = $false
            for ($i = 0; $i -lt 25; $i++) {
                if ($null -eq (Get-Process -Id $targetPid -ErrorAction SilentlyContinue)) {
                    $stopped = $true
                    break
                }
                Start-Sleep -Milliseconds 200
            }

            if (-not $stopped) {
                Write-Warn "PID $targetPid did not exit gracefully within 5s; forcing termination..."
                Stop-Process -Id $targetPid -Force -ErrorAction SilentlyContinue
                Start-Sleep -Milliseconds 300
            }

            if ($null -eq (Get-Process -Id $targetPid -ErrorAction SilentlyContinue)) {
                Write-Ok "Stopped ARTEX process (PID $targetPid)."
            }
            else {
                Write-Warn "Process PID $targetPid is still active; check permissions."
            }
        }
    }

    # 3. Clean up stale PID files if present
    $pidFiles = @(
        (Join-Path $dataDir 'artex.pid'),
        (Join-Path $RepoRoot 'artex.pid')
    )
    foreach ($pf in $pidFiles) {
        if (Test-Path -LiteralPath $pf) {
            Remove-Item -LiteralPath $pf -Force -ErrorAction SilentlyContinue
            Write-Info "Removed PID file: $pf"
        }
    }

    # 4. Optionally stop local portable PostgreSQL
    if ($StopDb) {
        $resolvedPgDataDir = Resolve-RepoPath -BaseDir $RepoRoot -PathValue $PgDataDir
        $pgVersionFile = Join-Path $resolvedPgDataDir 'PG_VERSION'
        if (-not (Test-Path -LiteralPath $pgVersionFile)) {
            Write-Info "No local PostgreSQL cluster found at '$resolvedPgDataDir'; nothing to stop."
        }
        else {
            $pgBin = Find-PgBinDir -ExplicitDir $PgBinDir -RepoRoot $RepoRoot
            if ([string]::IsNullOrWhiteSpace($pgBin)) {
                throw "Cannot stop PostgreSQL at '$resolvedPgDataDir': pg_ctl.exe was not found. Pass -PgBinDir."
            }
            $pgCtl = Join-Path $pgBin 'pg_ctl.exe'

            $prevPref = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            $global:LASTEXITCODE = 0
            & $pgCtl status -D $resolvedPgDataDir 2>$null | Out-Null
            $statusExit = $LASTEXITCODE
            $ErrorActionPreference = $prevPref

            if ($statusExit -ne 0) {
                Write-Info "Local PostgreSQL ($resolvedPgDataDir) is not running."
            }
            else {
                Write-Info "Stopping local PostgreSQL on port $PgPort (data: $resolvedPgDataDir, mode: fast)..."
                $argParts = @(
                    'stop',
                    '-D', (Quote-WinArg $resolvedPgDataDir),
                    '-m', 'fast',
                    '-w'
                )
                $proc = Start-Process -FilePath $pgCtl -ArgumentList ($argParts -join ' ') -NoNewWindow -Wait -PassThru
                if ($proc.ExitCode -ne 0) {
                    throw "pg_ctl.exe stop exited with code $($proc.ExitCode)."
                }
                Write-Ok "Local PostgreSQL stopped cleanly."
            }
        }
    }
    else {
        Write-Info 'PostgreSQL was left running (pass -StopDb or run "stop.bat -StopDb" to stop local PostgreSQL too).'
    }

    Write-Ok 'Stop sequence complete. Run .\scripts\windows\start-win.ps1 (or remove data\.stop and run start.bat) to start again.'
    exit 0
}
catch {
    Write-Fail $_.Exception.Message
    exit 1
}
