<#
.SYNOPSIS
    Builds a Claude Desktop extension (.mcpb) for one mssql-mcp-toolkit server.

.DESCRIPTION
    Builds a self-contained MCP Bundle for one database that a user installs by
    double-clicking. Everything comes from the parameters; no client config is
    read. The bundled server runs with:

      --conn-string-file=<-ConnStringFile> (or --conn-string=<-ConnString>)
      --tool-prefix=<-ToolPrefix>
      --query-tools=<bundled copy of -QueryTools> --query-tools-only --read-only
      <-ExtraArgs>

    The script:

      * builds a fresh, pure-Go mssql-mcp-toolkit.exe (windows/amd64) from this repo;
      * copies the --query-tools YAML and every file it pulls in through
        `include:` into the bundle, and points --query-tools at the bundled copy;
      * passes --query-tools-only, so the bundle exposes only your YAML tools:
        no <prefix>_query (ad hoc T-SQL, which can also read the system
        catalog) and no <prefix>_get_metadata / <prefix>_list_metadata;
      * refuses -ExtraArgs a bundle cannot or should not use: --calc-sql
        (SQLite over stored results), --metadata-*, the plot server's --data-*
        and the HTTP transport's --http-*;
      * reads the connection string from -ConnStringFile at run time, so no
        password is in the bundle (the file lives on a share with an ACL that
        limits who can read it); or, with -ConnString, bakes in a connection
        string that uses Windows (integrated) authentication and so carries no
        password - one that does carry a password is refused;
      * starts the bundled server and lists its tools, checking that the
        bundled tool files load the same tools as the originals;
      * writes manifest.json and zips everything into <name>-<version>.mcpb.

    With -IncludeMac the bundle also carries a universal macOS binary (Intel
    and Apple Silicon). The Mac command reads the connection-string file as an
    smb://server/share/path URL: the server mounts the share the way Finder's
    Connect to Server does (keychain or Kerberos login, else the macOS sign-in
    dialog once), so users see no install form on either platform. Without
    -IncludeMac the bundle is Windows only.

.PARAMETER Name
    Machine name of the bundle, e.g. "schooltool". The file is <Name>-<Version>.mcpb.

.PARAMETER ToolPrefix
    The server's --tool-prefix, e.g. "st". Built-in tools are named <prefix>_show
    and so on.

.PARAMETER QueryTools
    The root query-tools YAML file. It and every file it includes are bundled.

.PARAMETER ConnStringFile
    Where users' machines read the connection string from: a UNC path such as
    \\fileserver.example.local\mcp$\schooltool.conn, or the same file as
    smb://fileserver.example.local/mcp$/schooltool.conn. Windows gets the UNC
    form, macOS the smb:// form. Give this or -ConnString, not both.

.PARAMETER ConnString
    A connection string to bake into the bundle as --conn-string, for Windows
    (integrated) authentication, e.g.
    'server=sqlhost.example.local;database=Sales;trusted_connection=yes'. It
    must not carry a password: the bundle is a zip anyone who has it can read.
    Every user connects as their own Windows account, so each needs read access
    in SQL Server. Windows only: cannot be combined with -IncludeMac. Give this
    or -ConnStringFile, not both.

.PARAMETER ExtraArgs
    Other mssql-mcp-toolkit flags to pass through, e.g. @('--max-rows=500',
    '--query-timeout=60s'). Flags this script sets itself, and flags a bundle
    cannot use (--data-*, --http-*, --transport, --calc-sql, --metadata-*), are
    refused.

.PARAMETER AllowWrites
    Leave out --read-only. Only for YAML tools that must write.

.PARAMETER Version
    Bundle version (semver). Claude Desktop shows it, and an install with a
    higher version replaces the older one.

.PARAMETER DisplayName
    Name shown in Claude Desktop. Defaults to Name.

.PARAMETER Description
    One-line description shown in Claude Desktop.

.PARAMETER Author
    Author name shown in Claude Desktop.

.PARAMETER IconPath
    Optional PNG icon (a square image, e.g. 256x256).

.PARAMETER OutDir
    Output folder. Defaults to bundle\dist next to this script.

.PARAMETER IncludeMac
    Also build darwin/amd64 and darwin/arm64, merge them into one universal
    binary, and declare the bundle for macOS as well as Windows.

.PARAMETER SkipValidation
    Skip starting the built server to compare tool lists.

.EXAMPLE
    .\bundle\build-bundle.ps1 `
        -Name schooltool -DisplayName SchoolTool -Version 1.0.0 `
        -ToolPrefix st `
        -QueryTools C:\Users\me\projects\st-query-tools\st-query-tools.yaml `
        -ConnStringFile '\\fileserver.example.local\mcp$\schooltool.conn' `
        -IncludeMac

.EXAMPLE
    .\bundle\build-bundle.ps1 `
        -Name sales -DisplayName Sales -Version 1.0.0 `
        -ToolPrefix sales `
        -QueryTools C:\Users\me\projects\sales-tools\sales-tools.yaml `
        -ConnString 'server=sqlhost.example.local;database=Sales;trusted_connection=yes;encrypt=true'
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory)] [ValidatePattern('^[A-Za-z0-9][A-Za-z0-9_-]*$')] [string] $Name,
    [Parameter(Mandatory)] [ValidatePattern('^[A-Za-z0-9_]+$')] [string] $ToolPrefix,
    [Parameter(Mandatory)] [string] $QueryTools,
    [string] $ConnStringFile,
    [string] $ConnString,
    [string[]] $ExtraArgs = @(),
    [switch] $AllowWrites,
    [ValidatePattern('^\d+\.\d+\.\d+([-+][0-9A-Za-z.-]+)?$')]
    [string] $Version = '1.0.0',
    [string] $DisplayName,
    [string] $Description,
    [string] $Author = 'IT Services',
    [string] $IconPath,
    [string] $OutDir,
    [switch] $IncludeMac,
    [switch] $SkipValidation
)

Set-StrictMode -Version 3
$ErrorActionPreference = 'Stop'

$RepoRoot = Split-Path $PSScriptRoot -Parent

# Exactly one source for the connection string.
if ([string]::IsNullOrWhiteSpace($ConnStringFile) -eq [string]::IsNullOrWhiteSpace($ConnString)) {
    throw 'Give exactly one of -ConnStringFile and -ConnString.'
}
if ($ConnString) {
    $ConnString = $ConnString.Trim()
    # The bundle is a zip: anything in its manifest is readable by whoever has
    # the file. Only a string that authenticates as the user may be baked in.
    if ($ConnString -match '(?i)(^|;)\s*(password|pwd)\s*=' -or $ConnString -match '://[^/@\s]+:[^/@\s]*@') {
        throw '-ConnString carries a password, which would ship inside the bundle to every user. Use Windows authentication (trusted_connection=yes), or put the string in a file on a share and pass -ConnStringFile.'
    }
    if ($ConnString -notmatch '(?i)(trusted_connection|integrated security)\s*=\s*(yes|true|sspi)|authenticator\s*=\s*winsspi') {
        Write-Warning '-ConnString does not ask for Windows authentication (trusted_connection=yes); check that users can connect with it.'
    }
    if ($IncludeMac) { throw '-ConnString is for Windows authentication, which the macOS build cannot use. Leave out -IncludeMac, or use -ConnStringFile.' }
}
if (-not $OutDir) { $OutDir = Join-Path $PSScriptRoot 'dist' }
if (-not $DisplayName) { $DisplayName = $Name }
if (-not $Description) { $Description = "SQL Server query tools for $DisplayName." }

$ExeName = 'mssql-mcp-toolkit.exe'
$MacExeRel = 'server/darwin/mssql-mcp-toolkit'   # universal Mach-O, no extension
$DirToken = '${__dirname}'   # Claude Desktop replaces it with the install folder

# Flags a bundle cannot honour: the plot server's data listener, and the HTTP
# transport (Claude Desktop always launches a bundle over stdio).
$StripFlags = @(
    'data-addr', 'data-auth-token-file', 'data-url-ttl', 'data-url-base', 'data-plot-tool',
    'http-addr', 'http-stateless', 'http-log', 'http-log-headers', 'http-auth-token-file', 'user-header',
    # No model-written SQL and no server inspection: --query-tools-only (added
    # below) removes <prefix>_query and the metadata tools, so their settings go
    # too, and --calc-sql would add a SQL tool of its own.
    'calc-sql', 'query-fn-desc',
    'metadata-file', 'metadata-dir', 'metadata-dir-schema', 'get-metadata-fn-desc', 'list-metadata-fn-desc'
)
# Built-in tools that must never be in a bundle (without their <prefix>_).
$ForbiddenTools = @('query', 'get_metadata', 'list_metadata', 'calc_sql')

function Write-Step([string] $msg) { Write-Host "==> $msg" -ForegroundColor Cyan }

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# Quotes one argument the way CommandLineToArgvW (and Go on Windows) splits it.
function ConvertTo-CommandLineArg([string] $a) {
    if ($a -ne '' -and $a -notmatch '[\s"]') { return $a }
    $sb = New-Object System.Text.StringBuilder
    [void]$sb.Append('"')
    $bs = 0
    foreach ($c in $a.ToCharArray()) {
        if ($c -eq '\') { $bs++; continue }
        if ($c -eq '"') { [void]$sb.Append('\' * ($bs * 2 + 1)).Append('"'); $bs = 0; continue }
        [void]$sb.Append('\' * $bs).Append($c); $bs = 0
    }
    [void]$sb.Append('\' * ($bs * 2)).Append('"')
    $sb.ToString()
}

# Runs a program and returns @{ Code; StdOut; StdErr } without PowerShell
# turning native stderr into errors.
function Invoke-Program([string] $exe, [string[]] $argv, [string[]] $stdinLines, [int] $timeoutSec = 60, [string] $waitForPattern) {
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $exe
    $psi.WorkingDirectory = $RepoRoot
    $psi.Arguments = (@($argv) | ForEach-Object { ConvertTo-CommandLineArg $_ }) -join ' '
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $utf8 = New-Object System.Text.UTF8Encoding $false
    $psi.StandardOutputEncoding = $utf8
    $psi.StandardErrorEncoding = $utf8

    $p = [System.Diagnostics.Process]::Start($psi)
    $errTask = $p.StandardError.ReadToEndAsync()
    foreach ($l in @($stdinLines)) { if ($null -ne $l) { $p.StandardInput.WriteLine($l) } }
    $p.StandardInput.Flush()

    $out = New-Object System.Collections.Generic.List[string]
    $deadline = (Get-Date).AddSeconds($timeoutSec)
    $timedOut = $false
    while ($true) {
        $remaining = [int][Math]::Max(0, ($deadline - (Get-Date)).TotalMilliseconds)
        $t = $p.StandardOutput.ReadLineAsync()
        if (-not $t.Wait($remaining)) { $timedOut = $true; break }
        if ($null -eq $t.Result) { break }
        $out.Add($t.Result)
        if ($waitForPattern -and $t.Result -match $waitForPattern) { break }
    }
    try { $p.StandardInput.Close() } catch { }
    if (-not $p.WaitForExit(10000)) { try { $p.Kill() } catch { } ; [void]$p.WaitForExit(5000) }
    [pscustomobject]@{
        Code     = $(if ($p.HasExited) { $p.ExitCode } else { -1 })
        StdOut   = $out.ToArray()
        StdErr   = $errTask.Result
        TimedOut = $timedOut
    }
}

# Splits an args array (--name=value, --name value, --bool) into flag records. $boolFlags names the
# flags that never take a separate value token.
function ConvertFrom-ArgList([string[]] $argv, $boolFlags) {
    $list = New-Object System.Collections.Generic.List[object]
    for ($i = 0; $i -lt $argv.Count; $i++) {
        $a = $argv[$i]
        if ($a -match '^--?([A-Za-z0-9][A-Za-z0-9-]*)(=(.*))?$') {
            $name = $Matches[1]
            if ($Matches[2]) {
                $list.Add([pscustomobject]@{ Name = $name; Value = $Matches[3]; HasValue = $true })
            } elseif ($boolFlags.Contains($name)) {
                $list.Add([pscustomobject]@{ Name = $name; Value = $null; HasValue = $false })
            } else {
                if ($i + 1 -ge $argv.Count) { throw "Flag --$name has no value." }
                $i++
                $list.Add([pscustomobject]@{ Name = $name; Value = $argv[$i]; HasValue = $true })
            }
        } else {
            throw "Unexpected argument '$a': pass flags such as --max-rows=500."
        }
    }
    , $list
}

function ConvertTo-ArgList($flags) {
    foreach ($f in $flags) { if ($f.HasValue) { "--$($f.Name)=$($f.Value)" } else { "--$($f.Name)" } }
}

# \\server\share\a\b  <->  smb://server/share/a/b
function ConvertTo-SmbUrl([string] $unc) {
    $parts = @($unc.TrimStart('\') -split '\\' | Where-Object { $_ -ne '' })
    'smb://' + (($parts | ForEach-Object { [Uri]::EscapeDataString($_).Replace('%24', '$') }) -join '/')
}
function ConvertTo-UncPath([string] $smb) {
    $u = [Uri]$smb
    '\\' + $u.Host + ([Uri]::UnescapeDataString($u.AbsolutePath) -replace '/', '\')
}

function Remove-YamlComment([string] $s) { ($s -replace '(^|\s)#.*$', '').Trim() }
function Get-YamlScalar([string] $s) {
    $s = $s.Trim()
    if ($s -match '^"(.*)"$' -or $s -match "^'(.*)'$") { return $Matches[1] }
    $s
}

# Returns the top-level `include:` entries of one query-tools YAML file, in the
# block form (`include:` then `- path` lines) or the flow form (`include: [a, b]`).
function Get-YamlIncludes([string] $file) {
    $lines = @(Get-Content -LiteralPath $file -Encoding UTF8)
    $result = New-Object System.Collections.Generic.List[string]
    for ($i = 0; $i -lt $lines.Count; $i++) {
        if ($lines[$i] -notmatch '^include\s*:(.*)$') { continue }
        $rest = Remove-YamlComment $Matches[1]
        if ($rest -match '^\[(.*)\]$') {
            foreach ($part in ($Matches[1] -split ',')) {
                $v = Get-YamlScalar $part
                if ($v) { $result.Add($v) }
            }
        } elseif ($rest -ne '') {
            throw "${file}:$($i + 1): unsupported `include:` form '$rest'. Use a block list (- path) or [a, b]."
        } else {
            for ($j = $i + 1; $j -lt $lines.Count; $j++) {
                $l = $lines[$j]
                if ($l -match '^\s*(#.*)?$') { continue }
                if ($l -match '^\s*-\s+(.*)$') {
                    $v = Get-YamlScalar (Remove-YamlComment $Matches[1])
                    if ($v) { $result.Add($v) }
                    continue
                }
                break
            }
        }
    }
    , $result
}

# Collects a query-tools file and everything it includes, the same way the
# server resolves `include:` (relative to the including file; a directory pulls
# in its *.yaml / *.yml files, skipping names starting with "." or "_").
function Add-QueryToolsFile([string] $file, $seen) {
    $full = [System.IO.Path]::GetFullPath($file)
    if (-not $seen.Add($full)) { return }
    $dir = Split-Path $full -Parent
    foreach ($inc in (Get-YamlIncludes $full)) {
        $p = $inc
        if (-not [System.IO.Path]::IsPathRooted($p)) { $p = Join-Path $dir $p }
        $p = [System.IO.Path]::GetFullPath($p)
        if (Test-Path -LiteralPath $p -PathType Container) {
            Get-ChildItem -LiteralPath $p -File |
                Where-Object { $_.Extension -in '.yaml', '.yml' -and $_.Name -notmatch '^[._]' } |
                Sort-Object Name |
                ForEach-Object { Add-QueryToolsFile $_.FullName $seen }
        } elseif (Test-Path -LiteralPath $p -PathType Leaf) {
            Add-QueryToolsFile $p $seen
        } else {
            throw "$full includes '$inc', which does not exist ($p)."
        }
    }
}

function Get-RelativePath([string] $root, [string] $full) {
    $root = [System.IO.Path]::GetFullPath($root).TrimEnd('\') + '\'
    if (-not $full.StartsWith($root, [StringComparison]::OrdinalIgnoreCase)) { return $null }
    $full.Substring($root.Length)
}

function Copy-IntoStage([string] $src, [string] $stageRoot, [string] $rel) {
    $dest = Join-Path $stageRoot $rel
    New-Item -ItemType Directory -Force -Path (Split-Path $dest -Parent) | Out-Null
    Copy-Item -LiteralPath $src -Destination $dest -Force
}

# Starts the server with the given flags and a connection string that cannot
# connect, and returns the tools it lists. Tool files are loaded before the
# server connects, and a failed first connection is only a warning.
function Get-ServerTools([string] $exe, [string[]] $argv) {
    $init = '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"build-bundle","version":"1"}}}'
    $inited = '{"jsonrpc":"2.0","method":"notifications/initialized"}'
    $list = '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
    $r = Invoke-Program $exe $argv @($init, $inited, $list) 90 '"id"\s*:\s*2\b'
    $line = $r.StdOut | Where-Object { $_ -match '"id"\s*:\s*2\b' } | Select-Object -First 1
    if (-not $line) {
        throw "The server did not list its tools (exit code $($r.Code)$(if ($r.TimedOut) { ', timed out' })). Its log:`n$($r.StdErr)"
    }
    $resp = $line | ConvertFrom-Json
    if ($resp.PSObject.Properties['error'] -and $resp.error) { throw "tools/list failed: $($resp.error.message)" }
    @($resp.result.tools)
}

# ---------------------------------------------------------------------------
# 1. Check the inputs
# ---------------------------------------------------------------------------
# Resolve against PowerShell's current location (not .NET's), so relative paths work.
$queryToolsSource = (Resolve-Path -LiteralPath $QueryTools -ErrorAction Stop).ProviderPath
if (-not (Test-Path -LiteralPath $queryToolsSource -PathType Leaf)) { throw "-QueryTools is not a file: $queryToolsSource" }
if ($IconPath) { $IconPath = (Resolve-Path -LiteralPath $IconPath -ErrorAction Stop).ProviderPath }

# ---------------------------------------------------------------------------
# 2. Build the binary
# ---------------------------------------------------------------------------
$slug = ($Name.ToLowerInvariant() -replace '[^a-z0-9]+', '-').Trim('-')
if (-not $slug) { throw "Name '$Name' gives an empty bundle name." }
$stage = Join-Path $OutDir "$slug-$Version"
$mcpbPath = Join-Path $OutDir "$slug-$Version.mcpb"
if (Test-Path -LiteralPath $stage) { Remove-Item -LiteralPath $stage -Recurse -Force }
New-Item -ItemType Directory -Force -Path (Join-Path $stage 'server') | Out-Null
$exe = Join-Path $stage "server\$ExeName"

$go = Get-Command go -ErrorAction SilentlyContinue
$goExe = $(if ($go) { $go.Source } else { 'C:\Program Files\Go\bin\go.exe' })
if (-not (Test-Path -LiteralPath $goExe)) { throw "Go was not found on PATH or at $goExe." }
$work = Join-Path $OutDir ".work-$slug"
if (Test-Path -LiteralPath $work) { Remove-Item -LiteralPath $work -Recurse -Force }
New-Item -ItemType Directory -Force -Path $work | Out-Null

# Runs `go build` in the repo root for one target, pure Go (CGO_ENABLED=0).
function Invoke-GoBuild([string] $goos, [string] $goarch, [string] $out, [string] $pkg = '.', [string[]] $extra = @('-trimpath', '-ldflags=-s -w')) {
    $saved = @{ CGO_ENABLED = $env:CGO_ENABLED; GOOS = $env:GOOS; GOARCH = $env:GOARCH }
    try {
        $env:CGO_ENABLED = '0'; $env:GOOS = $goos; $env:GOARCH = $goarch
        $r = Invoke-Program $goExe (@('build') + $extra + @('-o', $out, $pkg)) @() 600
    } finally {
        foreach ($k in $saved.Keys) {
            if ($null -eq $saved[$k]) { Remove-Item "env:$k" -ErrorAction SilentlyContinue }
            else { Set-Item -Path "env:$k" -Value $saved[$k] }
        }
    }
    if ($r.Code -ne 0 -or -not (Test-Path -LiteralPath $out)) { throw "go build ($goos/$goarch $pkg) failed:`n$($r.StdErr)" }
}

# Runs the packaging helper (bundle/mcpbtool), built for this machine.
$mcpbTool = Join-Path $work 'mcpbtool.exe'
Invoke-GoBuild 'windows' 'amd64' $mcpbTool './bundle/mcpbtool' @()
function Invoke-McpbTool([string[]] $argv) {
    $r = Invoke-Program $mcpbTool $argv @() 300
    if ($r.Code -ne 0) { throw "mcpbtool $($argv[0]) failed:`n$($r.StdErr)" }
}

Write-Step "Building $ExeName (windows/amd64)"
Invoke-GoBuild 'windows' 'amd64' $exe

if ($IncludeMac) {
    Write-Step 'Building macOS binaries (darwin/amd64, darwin/arm64) and merging them'
    $thin = foreach ($arch in 'amd64', 'arm64') {
        $o = Join-Path $work "mssql-mcp-toolkit-darwin-$arch"
        Invoke-GoBuild 'darwin' $arch $o
        $o
    }
    $macExe = Join-Path $stage ($MacExeRel -replace '/', '\')
    New-Item -ItemType Directory -Force -Path (Split-Path $macExe -Parent) | Out-Null
    Invoke-McpbTool (@('fat', '-o', $macExe) + $thin)
}

# The binary's own --help says which flags are booleans (no separate value).
$help = Invoke-Program $exe @('-help') @() 30
$boolFlags = New-Object 'System.Collections.Generic.HashSet[string]'
$knownFlags = New-Object 'System.Collections.Generic.HashSet[string]'
foreach ($l in ($help.StdErr -split "`r?`n")) {
    if ($l -match '^  -([a-z0-9-]+)$') { [void]$boolFlags.Add($Matches[1]); [void]$knownFlags.Add($Matches[1]) }
    elseif ($l -match '^  -([a-z0-9-]+) ') { [void]$knownFlags.Add($Matches[1]) }
}
if ($knownFlags.Count -eq 0) { throw "Could not read the flag list from '$ExeName -help'." }

# ---------------------------------------------------------------------------
# 3. Rewrite the arguments
# ---------------------------------------------------------------------------
Write-Step 'Rewriting arguments'
# Flags this script sets from its own parameters; -ExtraArgs may not repeat them.
$Managed = @('conn-string', 'conn-string-file', 'tool-prefix', 'query-tools', 'query-tools-only', 'read-only', 'transport')
$final = New-Object System.Collections.Generic.List[object]
$notes = New-Object System.Collections.Generic.List[string]
$add = { param($n, $v) $final.Add([pscustomobject]@{ Name = $n; Value = $v; HasValue = ($null -ne $v) }) }

if (-not $AllowWrites) { & $add 'read-only' $null }
if ($ConnString) { & $add 'conn-string' $ConnString } else { & $add 'conn-string-file' $ConnStringFile }
& $add 'tool-prefix' $ToolPrefix
& $add 'query-tools' "$DirToken/tools/$(Split-Path $queryToolsSource -Leaf)"
& $add 'query-tools-only' $null

foreach ($f in (ConvertFrom-ArgList @($ExtraArgs) $boolFlags)) {
    if (-not $knownFlags.Contains($f.Name)) { throw "-ExtraArgs: $ExeName has no --$($f.Name) flag." }
    if ($Managed -contains $f.Name) { throw "-ExtraArgs: --$($f.Name) is set by this script's own parameters." }
    if ($StripFlags -contains $f.Name) { throw "-ExtraArgs: --$($f.Name) cannot be used in a bundle." }
    if ($f.HasValue -and $f.Value -match '^([A-Za-z]:\\|\\\\)') {
        throw "-ExtraArgs: --$($f.Name)=$($f.Value) is a path on this machine, which users' PCs will not have."
    }
    $final.Add($f)
}
$notes.Add('--query-tools-only: no ad hoc SQL or metadata tools')
if ($AllowWrites) { $notes.Add('--read-only left out (-AllowWrites)') }

$connFlag = $final | Where-Object Name -eq 'conn-string-file' | Select-Object -First 1
$connPath = $(if ($connFlag) { $connFlag.Value })
$connSmb = $null
if ($ConnString) {
    $notes.Add('--conn-string baked in (Windows authentication; no password in the bundle)')
} elseif ($connPath -match '^(?i)smb://') {
    # Windows gets the native UNC form; the server accepts either.
    $connSmb = $connPath
    $connPath = ConvertTo-UncPath $connPath
    $connFlag.Value = $connPath
} elseif ($connPath -match '^\\\\[^\\]+\\[^\\]+\\.') {
    $connSmb = ConvertTo-SmbUrl $connPath
} else {
    if ($IncludeMac) { throw "--conn-string-file=$connPath is not on a file share; with -IncludeMac pass a \\server\share\... or smb:// path." }
    Write-Warning "--conn-string-file=$connPath is not a UNC path (\\server\share\...). It must exist at that exact path on every user's PC."
}
if ($connPath -and -not (Test-Path -LiteralPath $connPath -PathType Leaf)) {
    Write-Warning "Cannot read $connPath from this machine. Create it before users install the bundle."
}

# ---------------------------------------------------------------------------
# 4. Copy the tool definitions
# ---------------------------------------------------------------------------
if ($queryToolsSource) {
    Write-Step "Collecting tool definitions from $queryToolsSource"
    $seen = New-Object 'System.Collections.Generic.HashSet[string]' ([StringComparer]::OrdinalIgnoreCase)
    Add-QueryToolsFile $queryToolsSource $seen
    $toolsRoot = Split-Path $queryToolsSource -Parent
    foreach ($file in $seen) {
        $rel = Get-RelativePath $toolsRoot $file
        if (-not $rel) { throw "$file is included from outside $toolsRoot; keep the tool tree under the root YAML's folder." }
        Copy-IntoStage $file $stage "tools\$rel"
    }
    Write-Host "    $($seen.Count) YAML file(s) bundled"

    # A connection string inside the YAML would ship to every user.
    $connLines = @(Get-ChildItem -LiteralPath (Join-Path $stage 'tools') -Recurse -File |
        Select-String -Pattern '^\s*-?\s*connectionString\s*:\s*\S')
    foreach ($m in $connLines) {
        if ($m.Line -match '(?i)(password|pwd)\s*=|://[^/@\s]+:[^/@\s]+@') {
            throw "$($m.Path):$($m.LineNumber) has a connectionString with a password. It would ship inside the bundle."
        }
        Write-Warning "$($m.Path):$($m.LineNumber) sets its own connectionString; users' PCs must be able to use it."
    }
}

if ($IconPath) { Copy-Item -LiteralPath $IconPath -Destination (Join-Path $stage 'icon.png') -Force }

$finalArgs = @(ConvertTo-ArgList $final)

# ---------------------------------------------------------------------------
# 5. Check the bundled tool files load the same tools as the originals
# ---------------------------------------------------------------------------
$tools = @()
if (-not $SkipValidation) {
    Write-Step 'Starting the bundled server to list its tools'
    $dummy = '--conn-string=Server=bundle-check.invalid;Database=bundle_check;Connection Timeout=5'
    $stageFwd = $stage -replace '\\', '/'
    $probe = @($finalArgs | Where-Object { $_ -notlike '--conn-string-file=*' -and $_ -notlike '--conn-string=*' } | ForEach-Object { $_.Replace($DirToken, $stageFwd) }) + $dummy
    $tools = @(Get-ServerTools $exe $probe)
    if ($queryToolsSource) {
        $orig = @($probe | ForEach-Object { if ($_ -like '--query-tools=*') { "--query-tools=$queryToolsSource" } else { $_ } })
        $origTools = @(Get-ServerTools $exe $orig)
        $diff = Compare-Object @($origTools | ForEach-Object name) @($tools | ForEach-Object name)
        if ($diff) {
            $missing = ($diff | ForEach-Object { "$($_.SideIndicator) $($_.InputObject)" }) -join "`n"
            throw "The bundled tool files do not load the same tools as the originals (<= only in originals, => only in bundle):`n$missing"
        }
    }
    $prefix = ($final | Where-Object Name -eq 'tool-prefix' | Select-Object -First 1)
    $forbidden = @($ForbiddenTools | ForEach-Object { $_; if ($prefix -and $prefix.Value) { "$($prefix.Value)_$_" } })
    $leaked = @($tools | Where-Object { $forbidden -contains $_.name } | ForEach-Object name)
    if ($leaked.Count -gt 0) { throw "The bundled server still exposes: $($leaked -join ', ')" }
    Write-Host "    $($tools.Count) tools listed; none of them runs model-written SQL"
}

# ---------------------------------------------------------------------------
# 6. Manifest and archive
# ---------------------------------------------------------------------------
Write-Step 'Writing manifest.json'
function Get-ShortDescription([string] $d) {
    if (-not $d) { return '' }
    $first = (($d -split "`r?`n`r?`n")[0] -replace '\s+', ' ').Trim()
    if ($first.Length -gt 300) { $first = $first.Substring(0, 297) + '...' }
    $first
}

$manifest = [ordered]@{
    manifest_version = '0.3'
    name             = $slug
    display_name     = $DisplayName
    version          = $Version
    description      = $Description
    author           = [ordered]@{ name = $Author }
    server           = [ordered]@{
        type        = 'binary'
        entry_point = "server/$ExeName"
        mcp_config  = [ordered]@{
            command = "$DirToken/server/$ExeName"
            args    = $finalArgs
        }
    }
    compatibility    = [ordered]@{ platforms = @('win32') }
}
if ($IncludeMac) {
    # Same flags on a Mac, but the connection-string file as smb://: macOS
    # cannot open \\server\share paths, and the server mounts the share itself.
    $macArgs = @($finalArgs | ForEach-Object {
        if ($_ -like '--conn-string-file=*') { "--conn-string-file=$connSmb" } else { $_ }
    })
    $manifest.server.mcp_config['platform_overrides'] = [ordered]@{
        darwin = [ordered]@{
            command = "$DirToken/$MacExeRel"
            args    = $macArgs
        }
    }
    $manifest.compatibility.platforms = @('win32', 'darwin')
}
if ($IconPath) { $manifest['icon'] = 'icon.png' }
if ($tools.Count -gt 0) {
    $manifest['tools'] = @($tools | ForEach-Object { [ordered]@{ name = $_.name; description = (Get-ShortDescription $_.description) } })
    $manifest['tools_generated'] = $false
} else {
    $manifest['tools_generated'] = $true
}
$json = $manifest | ConvertTo-Json -Depth 10
[System.IO.File]::WriteAllText((Join-Path $stage 'manifest.json'), $json, (New-Object System.Text.UTF8Encoding $false))

$mcpb = Get-Command mcpb -ErrorAction SilentlyContinue
if ($mcpb) {
    Write-Step 'Validating with mcpb'
    $v = Invoke-Program $mcpb.Source @('validate', (Join-Path $stage 'manifest.json')) @() 120
    if ($v.Code -ne 0) { throw "mcpb validate failed:`n$($v.StdOut -join "`n")`n$($v.StdErr)" }
}

Write-Step "Packing $mcpbPath"
if (Test-Path -LiteralPath $mcpbPath) { Remove-Item -LiteralPath $mcpbPath -Force }
$zipArgs = @('zip', '-o', $mcpbPath)
if ($IncludeMac) { $zipArgs += @('-exec', $MacExeRel) }
Invoke-McpbTool ($zipArgs + @($stage))
Remove-Item -LiteralPath $work -Recurse -Force

Write-Host ''
Write-Host "Built $mcpbPath" -ForegroundColor Green
foreach ($n in $notes) { Write-Host "    $n" }
Write-Host '    args:'
foreach ($a in $finalArgs) { Write-Host "      $a" }
if ($IncludeMac) { Write-Host "    on macOS: --conn-string-file=$connSmb" }
Write-Host ''
Write-Host "Users install it by double-clicking the .mcpb (or Claude Desktop > Settings > Extensions)."
if ($ConnString) {
    Write-Host "Every user connects as their own Windows account: each needs read access in SQL Server."
} else {
    Write-Host "Make sure $connPath holds the connection string and is readable by the users' group."
}
if ($IncludeMac) {
    Write-Host 'Mac users: the share is mounted on first launch; without a saved keychain or Kerberos login, macOS asks them to sign in once.'
}
