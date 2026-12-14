<#
.SYNOPSIS
    Native Windows (Zero-Docker) installer and builder for ARTEX Continue.

.DESCRIPTION
    Prepares PostgreSQL (portable EDB zip or an existing PostgreSQL instance),
    generates config.json, builds the embedded Next.js static frontend and
    Go single binary (artex.exe), and smoke-checks the resulting executable.

    Compatible with Windows PowerShell 5.1 and PowerShell 7+.

.PARAMETER PgBinDir
    Path to the PostgreSQL bin directory containing pg_ctl.exe / initdb.exe / psql.exe.
    If omitted, auto-discovers .\pgsql\bin, ..\pgsql\bin, PATH, and
    C:\Program Files\PostgreSQL\*\bin.

.PARAMETER PgDataDir
    Local portable PostgreSQL data directory. Relative paths are resolved from
    the repository root. Default: .\pgdata

.PARAMETER PgPort
    PostgreSQL TCP port. Default: 5432

.PARAMETER DbHost
    PostgreSQL host address. Default: 127.0.0.1

.PARAMETER DbName
    Target PostgreSQL database name. Default: artex

.PARAMETER DbUser
    PostgreSQL role / superuser name. Default: artex

.PARAMETER DbPassword
    PostgreSQL password. When initializing a new portable PostgreSQL cluster,
    a strong random 24-character password is generated automatically if omitted.

.PARAMETER Addr
    Default HTTP listen address shown in next-step instructions. Default: :8787

.PARAMETER Proxy
    Default recording proxy address shown in next-step instructions.
    Default: 127.0.0.1:8788

.PARAMETER DefaultMode
    Initial default work mode written to config.json: 'general' (General Autonomous
    Work Mode) or 'security' (Security Assessment Mode with original built-in
    security prompts). If omitted, reads ARTEX_DEFAULT_MODE or prompts interactively
    when writing config.json. Both modes remain built in and switchable anytime.

.PARAMETER SkipBuild
    Skip Node/npm frontend build and Go compilation (use an existing artex.exe).

.PARAMETER ForceConfig
    Overwrite an existing config.json instead of preserving it.

.EXAMPLE
    .\scripts\windows\install-win.ps1

.EXAMPLE
    .\scripts\windows\install-win.ps1 -PgBinDir .\pgsql\bin -PgPort 5433 -Addr :8787

.EXAMPLE
    .\scripts\windows\install-win.ps1 -DefaultMode general -ForceConfig

.EXAMPLE
    .\scripts\windows\install-win.ps1 -SkipBuild -DbPassword "StrongPassword123"
#>
[CmdletBinding()]
param(
    [string]$PgBinDir = '',
    [string]$PgDataDir = '.\pgdata',
    [int]$PgPort = 5432,
    [string]$DbHost = '127.0.0.1',
    [string]$DbName = 'artex',
    [string]$DbUser = 'artex',
    [string]$DbPassword = '',
    [string]$Addr = ':8787',
    [string]$Proxy = '127.0.0.1:8788',
    [ValidateSet('', 'general', 'security')]
    [string]$DefaultMode = '',
    [switch]$SkipBuild,
    [switch]$ForceConfig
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

function Append-Utf8NoBom {
    param(
        [string]$FilePath,
        [string]$Content
    )
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::AppendAllText($FilePath, $Content, $utf8NoBom)
}

function New-RandomPassword {
    param([int]$Length = 24)
    $alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789'
    $maxValid = 248 # 62 * 4, avoids modulo bias
    $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    try {
        $chars = New-Object System.Collections.Generic.List[char]
        $buf = New-Object byte[] 32
        while ($chars.Count -lt $Length) {
            $rng.GetBytes($buf)
            foreach ($b in $buf) {
                if ($b -lt $maxValid) {
                    $chars.Add($alphabet[$b % $alphabet.Length])
                    if ($chars.Count -ge $Length) {
                        break
                    }
                }
            }
        }
        return (-join $chars.ToArray())
    }
    finally {
        $rng.Dispose()
    }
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

function Test-IsLocalHost {
    param([string]$HostName)
    $h = $HostName.Trim().ToLowerInvariant()
    return ($h -eq '127.0.0.1' -or $h -eq 'localhost' -or $h -eq '::1' -or $h -eq '[::1]')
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

function Invoke-Native {
    param(
        [string]$FilePath,
        [string[]]$Arguments = @()
    )
    $prevPref = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $global:LASTEXITCODE = 0
        & $FilePath @Arguments
        return $LASTEXITCODE
    }
    finally {
        $ErrorActionPreference = $prevPref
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
        if (-not (Test-Path -LiteralPath $resolved -PathType Container)) {
            throw "Specified -PgBinDir does not exist: $resolved"
        }
        $hasCtl = Test-Path -LiteralPath (Join-Path $resolved 'pg_ctl.exe')
        $hasPsql = Test-Path -LiteralPath (Join-Path $resolved 'psql.exe')
        if (-not ($hasCtl -or $hasPsql)) {
            throw "Specified -PgBinDir does not contain pg_ctl.exe or psql.exe: $resolved"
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
        if ((Test-Path -LiteralPath (Join-Path $dir 'pg_ctl.exe')) -or
            (Test-Path -LiteralPath (Join-Path $dir 'psql.exe'))) {
            return [System.IO.Path]::GetFullPath($dir)
        }
    }

    foreach ($cmdName in @('pg_ctl.exe', 'psql.exe')) {
        $cmd = Get-Command $cmdName -ErrorAction SilentlyContinue
        if ($null -ne $cmd -and -not [string]::IsNullOrWhiteSpace($cmd.Source)) {
            return (Split-Path -Parent $cmd.Source)
        }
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
                if ((Test-Path -LiteralPath (Join-Path $binPath 'pg_ctl.exe')) -or
                    (Test-Path -LiteralPath (Join-Path $binPath 'psql.exe'))) {
                    return $binPath
                }
            }
        }
    }

    return ''
}

function Start-PortablePg {
    param(
        [string]$BinDir,
        [string]$DataDir,
        [int]$Port
    )
    $pgCtl = Join-Path $BinDir 'pg_ctl.exe'
    if (-not (Test-Path -LiteralPath $pgCtl)) {
        throw "pg_ctl.exe not found in $BinDir"
    }
    $pgLog = Join-Path $DataDir 'postgres.log'
    $argParts = @(
        'start',
        '-D', (Quote-WinArg $DataDir),
        '-l', (Quote-WinArg $pgLog),
        '-o', (Quote-WinArg "-p $Port"),
        '-w'
    )
    $argString = ($argParts -join ' ')
    Write-Info "Starting local PostgreSQL on 127.0.0.1:$Port (data: $DataDir)..."
    # Use Start-Process without output redirection so postgres.exe never inherits
    # PowerShell pipeline handles and hangs the script.
    $proc = Start-Process -FilePath $pgCtl -ArgumentList $argString -NoNewWindow -Wait -PassThru
    if ($proc.ExitCode -ne 0) {
        throw "pg_ctl.exe start exited with code $($proc.ExitCode). Inspect log: $pgLog"
    }
}

function Ensure-DatabaseExists {
    param(
        [string]$BinDir,
        [string]$HostName,
        [int]$Port,
        [string]$User,
        [string]$Password,
        [string]$Database,
        [bool]$Required
    )
    $psql = Join-Path $BinDir 'psql.exe'
    if (-not (Test-Path -LiteralPath $psql)) {
        if ($Required) {
            throw "psql.exe not found in $BinDir; cannot verify or create database '$Database'."
        }
        Write-Warn "psql.exe not found; ensure database '$Database' exists before starting ARTEX."
        return $false
    }

    $tmpCheckSql = Join-Path ([System.IO.Path]::GetTempPath()) ("artex-pg-check-" + [guid]::NewGuid().ToString('N') + '.sql')
    $tmpCreateSql = Join-Path ([System.IO.Path]::GetTempPath()) ("artex-pg-create-" + [guid]::NewGuid().ToString('N') + '.sql')
    $prevPgPassword = $env:PGPASSWORD
    $hasPrevPgPassword = Test-Path Env:PGPASSWORD
    $prevPref = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'

    try {
        if (-not [string]::IsNullOrEmpty($Password)) {
            $env:PGPASSWORD = $Password
        }

        Write-Utf8NoBom -FilePath $tmpCheckSql -Content "SELECT 1 FROM pg_database WHERE datname = :'dbname';`n"
        $global:LASTEXITCODE = 0
        $outLines = & $psql -h $HostName -p "$Port" -U $User -d postgres -X -t -A -v ON_ERROR_STOP=1 -v "dbname=$Database" -f $tmpCheckSql 2>&1
        $checkExit = $LASTEXITCODE

        if ($checkExit -ne 0) {
            $detail = (($outLines | ForEach-Object { $_.ToString() }) -join ' ').Trim()
            if ($Required) {
                throw "Failed to connect to PostgreSQL as user '$User' on ${HostName}:${Port}: $detail"
            }
            Write-Warn "Could not verify database '$Database' via psql (user '$User' on ${HostName}:${Port}): $detail"
            Write-Warn "Verify credentials in config.json and ensure database '$Database' exists (or set ARTEX_PG_AUTO_CREATE=1 on first boot)."
            return $false
        }

        $exists = (($outLines | ForEach-Object { $_.ToString().Trim() }) -join '')
        if ($exists -eq '1') {
            Write-Ok "Database '$Database' already exists."
            return $true
        }

        Write-Info "Creating database '$Database'..."
        Write-Utf8NoBom -FilePath $tmpCreateSql -Content "CREATE DATABASE :`"dbname`";`n"
        $global:LASTEXITCODE = 0
        $createOut = & $psql -h $HostName -p "$Port" -U $User -d postgres -X -v ON_ERROR_STOP=1 -v "dbname=$Database" -f $tmpCreateSql 2>&1
        $createExit = $LASTEXITCODE
        if ($createExit -ne 0) {
            $detail = (($createOut | ForEach-Object { $_.ToString() }) -join ' ').Trim()
            if ($Required) {
                throw "Failed to create database '$Database': $detail"
            }
            Write-Warn "Could not create database '$Database': $detail"
            return $false
        }

        Write-Ok "Created database '$Database'."
        return $true
    }
    finally {
        $ErrorActionPreference = $prevPref
        if ($hasPrevPgPassword) {
            $env:PGPASSWORD = $prevPgPassword
        }
        else {
            Remove-Item Env:PGPASSWORD -ErrorAction SilentlyContinue
        }
        Remove-Item -LiteralPath $tmpCheckSql -Force -ErrorAction SilentlyContinue
        Remove-Item -LiteralPath $tmpCreateSql -Force -ErrorAction SilentlyContinue
    }
}

function Test-IsInteractiveSession {
    if (-not [Environment]::UserInteractive) {
        return $false
    }
    try {
        if ([Console]::IsInputRedirected) {
            return $false
        }
    }
    catch {
        return $false
    }
    try {
        if ($null -ne $Host -and $Host.Name -eq 'ServerRemoteHost') {
            return $false
        }
    }
    catch {
    }
    return $true
}

function Read-ConfigDefaultMode {
    param([string]$ConfigFile)
    if (-not (Test-Path -LiteralPath $ConfigFile)) {
        return ''
    }
    try {
        $raw = [System.IO.File]::ReadAllText($ConfigFile, [System.Text.Encoding]::UTF8)
        $parsed = $raw | ConvertFrom-Json
        if ($null -ne $parsed) {
            $prop = $parsed.PSObject.Properties['default_task_mode']
            if ($null -ne $prop -and -not [string]::IsNullOrWhiteSpace([string]$prop.Value)) {
                $v = ([string]$prop.Value).Trim().ToLowerInvariant()
                if ($v -eq 'general' -or $v -eq 'security') {
                    return $v
                }
            }
        }
    }
    catch {
    }
    return ''
}

function Select-DefaultTaskMode {
    param([string]$RequestedMode)

    if (-not [string]::IsNullOrWhiteSpace($RequestedMode)) {
        return $RequestedMode.Trim().ToLowerInvariant()
    }

    $envRaw = if (Test-Path Env:ARTEX_DEFAULT_MODE) { [string]$env:ARTEX_DEFAULT_MODE } else { '' }
    if (-not [string]::IsNullOrWhiteSpace($envRaw)) {
        $envNorm = $envRaw.Trim().ToLowerInvariant()
        if ($envNorm -eq 'general' -or $envNorm -eq 'security') {
            Write-Info "Using ARTEX_DEFAULT_MODE=$envNorm from environment."
            return $envNorm
        }
        Write-Warn "Ignoring invalid ARTEX_DEFAULT_MODE='$envRaw' (expected 'general' or 'security')."
    }

    if (-not (Test-IsInteractiveSession)) {
        Write-Info "Non-interactive session detected; defaulting initial mode to 'security' (pass -DefaultMode general|security to preselect)."
        return 'security'
    }

    Write-Host ''
    Write-Host 'Select initial default work mode:' -ForegroundColor Cyan
    Write-Host '  [1] general  - General Autonomous Work Mode (24h software eng / research / data / ops)'
    Write-Host '  [2] security - Security Assessment Mode (original built-in security prompts & pentest workflow)'
    Write-Host '  Note: Both modes and all original security prompts are built in and switchable anytime in the UI or /setup.' -ForegroundColor DarkGray

    while ($true) {
        $ans = Read-Host 'Choose initial mode [1=general, 2=security] (default: 2 / security)'
        if ($null -eq $ans) {
            return 'security'
        }
        switch ($ans.Trim().ToLowerInvariant()) {
            '' { return 'security' }
            '2' { return 'security' }
            'security' { return 'security' }
            's' { return 'security' }
            '1' { return 'general' }
            'general' { return 'general' }
            'g' { return 'general' }
            default {
                Write-Warn "Invalid choice '$ans'. Enter 1 (general) or 2 (security)."
            }
        }
    }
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

function Show-PortablePgHelp {
    param([string]$RepoRoot)
    Write-Host ''
    Write-Fail 'PostgreSQL is neither running on the configured port nor found locally.'
    Write-Host ''
    Write-Host 'To run ARTEX natively on Windows without Docker (Portable PostgreSQL):' -ForegroundColor Yellow
    Write-Host '  1. Download the official EDB Windows x86-64 PostgreSQL binaries (.zip, PG 16+):'
    Write-Host '     https://www.enterprisedb.com/download-postgresql-binaries' -ForegroundColor Cyan
    Write-Host "  2. Extract the archive so pg_ctl.exe is located at:"
    Write-Host "     $(Join-Path (Join-Path $RepoRoot 'pgsql') 'bin\pg_ctl.exe')"
    Write-Host '     (or place it in ..\pgsql\bin, add it to PATH, or pass -PgBinDir <path>)'
    Write-Host '  3. Re-run this installer in a regular (non-Administrator) PowerShell window:'
    Write-Host '     .\scripts\windows\install-win.ps1' -ForegroundColor Green
    Write-Host ''
    Write-Host 'Alternatively, start an existing PostgreSQL 16+ service on the target port and re-run.'
    Write-Host ''
}

try {
    # Validate inputs
    if ($PgPort -lt 1 -or $PgPort -gt 65535) {
        throw "Invalid -PgPort '$PgPort': must be between 1 and 65535."
    }
    if ($DbName -notmatch '^[a-zA-Z_][a-zA-Z0-9_-]*$') {
        throw "Invalid -DbName '$DbName': must start with a letter or underscore and contain only letters, digits, '_' or '-'."
    }
    if ($DbUser -notmatch '^[a-zA-Z_][a-zA-Z0-9_-]*$') {
        throw "Invalid -DbUser '$DbUser': must start with a letter or underscore and contain only letters, digits, '_' or '-'."
    }

    $RepoRoot = [System.IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..'))
    $resolvedPgDataDir = Resolve-RepoPath -BaseDir $RepoRoot -PathValue $PgDataDir
    $configPath = Join-Path $RepoRoot 'config.json'
    $artexExe = Join-Path $RepoRoot 'artex.exe'

    Write-Host '======================================================' -ForegroundColor Cyan
    Write-Host '  ARTEX Continue -- Windows Native Setup (Zero-Docker)' -ForegroundColor Cyan
    Write-Host '======================================================' -ForegroundColor Cyan
    Write-Info "Repository root : $RepoRoot"
    Write-Info "PostgreSQL target: ${DbHost}:${PgPort} (db=$DbName, user=$DbUser)"

    # 1. Discover PostgreSQL binaries (optional if PG is already running)
    $pgBin = Find-PgBinDir -ExplicitDir $PgBinDir -RepoRoot $RepoRoot
    if (-not [string]::IsNullOrWhiteSpace($pgBin)) {
        Write-Ok "PostgreSQL binaries: $pgBin"
    }
    else {
        Write-Info 'No local PostgreSQL binaries found in .\pgsql\bin, ..\pgsql\bin, PATH, or Program Files.'
    }

    # 2. Ensure PostgreSQL is initialized and running
    $effectiveDbPassword = $DbPassword
    $generatedPassword = $false
    $pgAlreadyListening = Test-PgReady -BinDir $pgBin -HostName $DbHost -Port $PgPort
    $usedExistingPgWithoutPassword = $false

    if ($pgAlreadyListening) {
        Write-Ok "Detected running PostgreSQL on ${DbHost}:${PgPort}."
        if (-not [string]::IsNullOrWhiteSpace($pgBin) -and
            (-not [string]::IsNullOrEmpty($effectiveDbPassword) -or (Test-Path Env:PGPASSWORD))) {
            $null = Ensure-DatabaseExists -BinDir $pgBin -HostName $DbHost -Port $PgPort `
                -User $DbUser -Password $effectiveDbPassword -Database $DbName -Required $false
        }
        else {
            $usedExistingPgWithoutPassword = [string]::IsNullOrEmpty($effectiveDbPassword)
            Write-Info "Using existing PostgreSQL on ${DbHost}:${PgPort}; ensure role '$DbUser' and database '$DbName' exist."
        }
    }
    else {
        if (-not (Test-IsLocalHost -HostName $DbHost)) {
            throw "Remote PostgreSQL at ${DbHost}:${PgPort} is not reachable."
        }

        if ([string]::IsNullOrWhiteSpace($pgBin)) {
            Show-PortablePgHelp -RepoRoot $RepoRoot
            exit 1
        }

        $pgVersionFile = Join-Path $resolvedPgDataDir 'PG_VERSION'
        if (-not (Test-Path -LiteralPath $pgVersionFile)) {
            $initdbExe = Join-Path $pgBin 'initdb.exe'
            if (-not (Test-Path -LiteralPath $initdbExe)) {
                throw "initdb.exe not found in $pgBin. Download the full PostgreSQL binaries zip."
            }

            if (Test-Path -LiteralPath $resolvedPgDataDir) {
                $existingItems = @(Get-ChildItem -LiteralPath $resolvedPgDataDir -Force -ErrorAction SilentlyContinue)
                if ($existingItems.Count -gt 0) {
                    throw "Directory '$resolvedPgDataDir' is not empty and has no PG_VERSION. Choose an empty -PgDataDir."
                }
            }
            else {
                $parentDataDir = Split-Path -Parent $resolvedPgDataDir
                if (-not [string]::IsNullOrWhiteSpace($parentDataDir) -and -not (Test-Path -LiteralPath $parentDataDir)) {
                    New-Item -ItemType Directory -Path $parentDataDir -Force | Out-Null
                }
            }

            if (Test-IsAdministrator) {
                Write-Warn 'Current shell is elevated (Administrator). PostgreSQL initdb/postgres on Windows normally refuses Administrator privileges.'
                Write-Warn 'If initialization fails below, re-run in a regular (non-Administrator) PowerShell window.'
            }

            if ([string]::IsNullOrEmpty($effectiveDbPassword)) {
                $effectiveDbPassword = New-RandomPassword -Length 24
                $generatedPassword = $true
                Write-Info 'Generated a strong random password for the new PostgreSQL cluster.'
            }

            $tmpPwFile = Join-Path ([System.IO.Path]::GetTempPath()) ("artex-pg-pw-" + [guid]::NewGuid().ToString('N') + '.tmp')
            try {
                Write-Utf8NoBom -FilePath $tmpPwFile -Content ($effectiveDbPassword + "`n")
                Write-Info "Initializing portable PostgreSQL cluster at $resolvedPgDataDir..."
                $initExit = Invoke-Native -FilePath $initdbExe -Arguments @(
                    '-D', $resolvedPgDataDir,
                    '-U', $DbUser,
                    '-E', 'UTF8',
                    '--no-locale',
                    '--auth=scram-sha-256',
                    "--pwfile=$tmpPwFile"
                )
                if ($initExit -ne 0) {
                    throw "initdb.exe failed with exit code $initExit. (If running as Administrator, re-run in a non-elevated PowerShell window.)"
                }
            }
            finally {
                Remove-Item -LiteralPath $tmpPwFile -Force -ErrorAction SilentlyContinue
            }

            # Pin loopback-only binding and configured port in postgresql.conf
            $pgConfPath = Join-Path $resolvedPgDataDir 'postgresql.conf'
            if (Test-Path -LiteralPath $pgConfPath) {
                $confPatch = "`r`n# Configured by ARTEX install-win.ps1`r`nlisten_addresses = '127.0.0.1'`r`nport = $PgPort`r`n"
                Append-Utf8NoBom -FilePath $pgConfPath -Content $confPatch
            }

            Write-Ok "Initialized PostgreSQL cluster at $resolvedPgDataDir."

            Start-PortablePg -BinDir $pgBin -DataDir $resolvedPgDataDir -Port $PgPort
            if (-not (Wait-PgReady -BinDir $pgBin -HostName '127.0.0.1' -Port $PgPort -TimeoutSec 30)) {
                throw "PostgreSQL did not become ready on 127.0.0.1:$PgPort within 30s."
            }
            Write-Ok "PostgreSQL is ready on 127.0.0.1:$PgPort."

            $null = Ensure-DatabaseExists -BinDir $pgBin -HostName '127.0.0.1' -Port $PgPort `
                -User $DbUser -Password $effectiveDbPassword -Database $DbName -Required $true
        }
        else {
            Write-Info "Found existing PostgreSQL data directory: $resolvedPgDataDir"
            if (Test-IsAdministrator) {
                Write-Warn 'Current shell is elevated (Administrator). PostgreSQL on Windows normally refuses Administrator privileges.'
            }

            Start-PortablePg -BinDir $pgBin -DataDir $resolvedPgDataDir -Port $PgPort
            if (-not (Wait-PgReady -BinDir $pgBin -HostName '127.0.0.1' -Port $PgPort -TimeoutSec 30)) {
                throw "PostgreSQL did not become ready on 127.0.0.1:$PgPort within 30s."
            }
            Write-Ok "PostgreSQL is ready on 127.0.0.1:$PgPort."

            if (-not [string]::IsNullOrEmpty($effectiveDbPassword) -or (Test-Path Env:PGPASSWORD)) {
                $null = Ensure-DatabaseExists -BinDir $pgBin -HostName '127.0.0.1' -Port $PgPort `
                    -User $DbUser -Password $effectiveDbPassword -Database $DbName -Required $false
            }
            else {
                $usedExistingPgWithoutPassword = $true
            }
        }
    }

    # 3. Generate config.json (preserve existing unless -ForceConfig)
    $chosenMode = ''
    if ((Test-Path -LiteralPath $configPath) -and (-not $ForceConfig)) {
        Write-Ok "Existing config.json preserved (pass -ForceConfig to overwrite)."
        if ($generatedPassword) {
            Write-Warn 'A brand-new PostgreSQL cluster was initialized with a newly generated password, but existing config.json was NOT overwritten.'
            Write-Warn 'Re-run with -ForceConfig (or pass -DbPassword matching your config.json) so ARTEX can authenticate.'
        }
        if (-not [string]::IsNullOrWhiteSpace($DefaultMode)) {
            Write-Warn "Existing config.json preserved; pass -ForceConfig to apply -DefaultMode '$DefaultMode' (or change mode anytime in /setup or the UI)."
        }
        $chosenMode = Read-ConfigDefaultMode -ConfigFile $configPath
    }
    else {
        $chosenMode = Select-DefaultTaskMode -RequestedMode $DefaultMode
        $cfgObj = [ordered]@{
            database = [ordered]@{
                host        = $DbHost
                port        = $PgPort
                user        = $DbUser
                password    = $effectiveDbPassword
                dbname      = $DbName
                sslmode     = 'disable'
                auto_create = $false
            }
            skill_dir         = ''
            integrity         = 'current'
            default_task_mode = $chosenMode
        }
        $jsonText = ($cfgObj | ConvertTo-Json -Depth 4) + "`r`n"
        Write-Utf8NoBom -FilePath $configPath -Content $jsonText
        Write-Ok "Wrote $configPath (UTF-8 without BOM; default_task_mode=$chosenMode)."
        if ($usedExistingPgWithoutPassword) {
            Write-Warn "PostgreSQL was already running and -DbPassword was not provided; set database.password in config.json before starting ARTEX."
        }
        elseif ($generatedPassword) {
            Write-Info 'Database credentials were written to config.json (keep this file private).'
        }
    }

    # 4. Build embedded frontend + Go single binary (unless -SkipBuild)
    if (-not $SkipBuild) {
        # Check Go
        $goCmd = Get-Command go.exe -ErrorAction SilentlyContinue
        if ($null -eq $goCmd) { $goCmd = Get-Command go -ErrorAction SilentlyContinue }
        if ($null -eq $goCmd) {
            throw 'Go is not installed or not in PATH. Install Go 1.26+ from https://go.dev/dl/'
        }
        $prevPref = $ErrorActionPreference
        $ErrorActionPreference = 'Continue'
        try {
            $goVerRaw = (& $goCmd.Source version 2>&1 | Out-String).Trim()
        }
        finally {
            $ErrorActionPreference = $prevPref
        }
        if ($goVerRaw -match 'go(\d+)\.(\d+)') {
            $goMaj = [int]$Matches[1]
            $goMin = [int]$Matches[2]
            if ($goMaj -lt 1 -or ($goMaj -eq 1 -and $goMin -lt 26)) {
                throw "Detected $goVerRaw, but ARTEX requires Go 1.26+. Upgrade from https://go.dev/dl/"
            }
        }
        Write-Ok "Go toolchain: $goVerRaw"

        # Check Node.js & npm
        $nodeCmd = Get-Command node.exe -ErrorAction SilentlyContinue
        if ($null -eq $nodeCmd) { $nodeCmd = Get-Command node -ErrorAction SilentlyContinue }
        if ($null -eq $nodeCmd) {
            throw 'Node.js is not installed or not in PATH. Install Node.js 20+ (22 LTS recommended) from https://nodejs.org/'
        }
        $npmCmd = Get-Command npm.cmd -ErrorAction SilentlyContinue
        if ($null -eq $npmCmd) { $npmCmd = Get-Command npm -ErrorAction SilentlyContinue }
        if ($null -eq $npmCmd) {
            throw 'npm is not installed or not in PATH. Install Node.js 20+ from https://nodejs.org/'
        }

        $prevPref = $ErrorActionPreference
        $ErrorActionPreference = 'Continue'
        try {
            $nodeVerRaw = (& $nodeCmd.Source -v 2>&1 | Out-String).Trim()
            $npmVerRaw = (& $npmCmd.Source -v 2>&1 | Out-String).Trim()
        }
        finally {
            $ErrorActionPreference = $prevPref
        }
        if ($nodeVerRaw -match '^v(\d+)\.') {
            $nodeMaj = [int]$Matches[1]
            if ($nodeMaj -lt 20) {
                Write-Warn "Detected Node.js $nodeVerRaw; Node.js 20+ (22 LTS recommended) is recommended."
            }
        }
        Write-Ok "Node.js: $nodeVerRaw  |  npm: $npmVerRaw"

        # Build frontend static export
        $webDir = Join-Path $RepoRoot 'web'
        $outDir = Join-Path $webDir 'out'
        $distDir = Join-Path (Join-Path (Join-Path $RepoRoot 'server') 'webui') 'dist'

        Push-Location $webDir
        try {
            Write-Info 'Installing frontend dependencies (npm ci)...'
            $ciExit = Invoke-Native -FilePath $npmCmd.Source -Arguments @('ci')
            if ($ciExit -ne 0) {
                throw "npm ci failed with exit code $ciExit."
            }

            Write-Info 'Building static frontend export (npm run build:static)...'
            $buildUiExit = Invoke-Native -FilePath $npmCmd.Source -Arguments @('run', 'build:static')
            if ($buildUiExit -ne 0) {
                throw "npm run build:static failed with exit code $buildUiExit."
            }
        }
        finally {
            Pop-Location
        }

        $outIndex = Join-Path $outDir 'index.html'
        if (-not (Test-Path -LiteralPath $outIndex)) {
            throw "Frontend static export missing expected file: $outIndex"
        }

        Write-Info 'Syncing web\out\* -> server\webui\dist\...'
        if (Test-Path -LiteralPath $distDir) {
            Remove-Item -LiteralPath $distDir -Recurse -Force
        }
        New-Item -ItemType Directory -Path $distDir -Force | Out-Null
        Copy-Item -Path (Join-Path $outDir '*') -Destination $distDir -Recurse -Force

        if (-not (Test-Path -LiteralPath (Join-Path $distDir 'index.html'))) {
            throw "Embedded frontend sync failed: $(Join-Path $distDir 'index.html') not found."
        }
        Write-Ok 'Embedded frontend assets synced to server\webui\dist.'

        # Compile artex.exe
        $prevCgo = $env:CGO_ENABLED
        $hasPrevCgo = Test-Path Env:CGO_ENABLED
        Push-Location $RepoRoot
        try {
            $env:CGO_ENABLED = '0'
            Write-Info 'Compiling single binary (CGO_ENABLED=0 go build -tags embedui -trimpath -o artex.exe ./cmd/artex)...'
            $goBuildExit = Invoke-Native -FilePath $goCmd.Source -Arguments @(
                'build', '-tags', 'embedui', '-trimpath', '-o', 'artex.exe', './cmd/artex'
            )
            if ($goBuildExit -ne 0) {
                throw "go build failed with exit code $goBuildExit."
            }
        }
        finally {
            Pop-Location
            if ($hasPrevCgo) {
                $env:CGO_ENABLED = $prevCgo
            }
            else {
                Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
            }
        }
        Write-Ok "Built $artexExe"
    }
    else {
        Write-Info 'Skipping frontend & Go build (-SkipBuild specified).'
        if (-not (Test-Path -LiteralPath $artexExe)) {
            throw "Cannot find $artexExe with -SkipBuild. Place artex.exe in the repository root or re-run without -SkipBuild."
        }
    }

    # 5. Smoke-check artex.exe -h
    Write-Info 'Running binary smoke check (.\artex.exe -h)...'
    $prevPref = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $global:LASTEXITCODE = 0
        $helpOut = (& $artexExe -h 2>&1 | ForEach-Object { $_.ToString() }) -join "`n"
        $smokeExit = $LASTEXITCODE
    }
    finally {
        $ErrorActionPreference = $prevPref
    }

    if (($smokeExit -ne 0 -and $smokeExit -ne 2) -or ($helpOut -notmatch '-addr')) {
        throw "Smoke check failed for $artexExe (exit=$smokeExit). Output:`n$helpOut"
    }
    Write-Ok 'Smoke check passed (artex.exe -h).'

    # 6. Print next steps
    $displayUrl = Format-DisplayUrl -ListenAddr $Addr
    $proxyLabel = if ([string]::IsNullOrEmpty($Proxy)) { 'disabled' } else { $Proxy }
    $proxyPsArg = if ([string]::IsNullOrEmpty($Proxy)) { '""' } else { $Proxy }
    $proxyBatArg = if ([string]::IsNullOrEmpty($Proxy)) { '-proxy=' } else { "-proxy $Proxy" }
    $modeLabel = if ([string]::IsNullOrWhiteSpace($chosenMode)) {
        'security (default; switchable anytime in /setup or UI)'
    }
    else {
        "$chosenMode (switchable anytime in /setup or UI)"
    }
    Write-Host ''
    Write-Host '======================================================' -ForegroundColor Green
    Write-Host '  ARTEX Continue is ready!' -ForegroundColor Green
    Write-Host '======================================================' -ForegroundColor Green
    Write-Host "  Web UI : $displayUrl"
    Write-Host "  Proxy  : $proxyLabel"
    Write-Host "  Config : $configPath"
    Write-Host "  Mode   : $modeLabel"
    Write-Host ''
    Write-Host 'Next steps:' -ForegroundColor Cyan
    if ($Addr -ne ':8787' -or $Proxy -ne '127.0.0.1:8788' -or $PgPort -ne 5432 -or $PgDataDir -ne '.\pgdata') {
        Write-Host "  Start (auto-starts local PG + guardian): .\scripts\windows\start-win.ps1 -Addr $Addr -Proxy $proxyPsArg -PgPort $PgPort -PgDataDir $PgDataDir"
        Write-Host "  Start (guardian only, PG already up)   : .\start.bat -addr $Addr $proxyBatArg"
    }
    else {
        Write-Host '  Start (auto-starts local PG + guardian): .\scripts\windows\start-win.ps1'
        Write-Host '  Start (guardian only, PG already up)   : .\start.bat'
    }
    Write-Host '  Stop ARTEX only                        : .\stop.bat'
    Write-Host '  Stop ARTEX + local portable PostgreSQL : .\scripts\windows\stop-win.ps1 -StopDb'
    Write-Host ''
    exit 0
}
catch {
    Write-Fail $_.Exception.Message
    exit 1
}
