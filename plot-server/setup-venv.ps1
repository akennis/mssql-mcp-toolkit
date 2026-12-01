<#
.SYNOPSIS
    Builds the Python venv the plot server (plotserver) runs in.

.DESCRIPTION
    Creates a venv with the "python" on PATH, installs requirements.txt into
    it, checks that the server's packages import, and prints the command that
    starts the server. Running it again on an existing
    venv reinstalls the pinned versions.

.PARAMETER VenvDir
    Where to create the venv. Default: plot-venv beside this script.

.EXAMPLE
    .\setup-venv.ps1
    .\setup-venv.ps1 C:\mcp-plot\venv
#>
param(
    [string]$VenvDir = (Join-Path $PSScriptRoot 'plot-venv')
)

$ErrorActionPreference = 'Stop'

function Fail([string]$message) {
    Write-Host "error: $message" -ForegroundColor Red
    exit 1
}

$requirements = Join-Path $PSScriptRoot 'requirements.txt'
if (-not (Test-Path $requirements)) {
    Fail "$requirements not found; run this script from the plot-server folder of the mssql-mcp-toolkit checkout"
}

$python = Get-Command python -ErrorAction SilentlyContinue
if (-not $python) {
    Fail 'no "python" on PATH; install Python 3.11 or later, or put it on PATH'
}

# Windows PowerShell drops double quotes from a native command's arguments,
# so the Python one-liners here use single quotes only.

# The pinned pandas needs Python 3.11 or later.
$version = & $python.Source -c 'import sys; print(''%d.%d.%d'' % sys.version_info[:3])'
if ($LASTEXITCODE -ne 0 -or -not $version) {
    Fail "$($python.Source) did not run; if it is the Microsoft Store alias, install Python from python.org or turn the alias off"
}
$parts = $version.Trim().Split('.')
if ([int]$parts[0] -lt 3 -or ([int]$parts[0] -eq 3 -and [int]$parts[1] -lt 11)) {
    Fail "python on PATH is $version; requirements.txt needs 3.11 or later"
}
Write-Host "Using Python $version ($($python.Source))"

if (-not (Test-Path $VenvDir)) {
    Write-Host "Creating venv in $VenvDir"
    & $python.Source -m venv $VenvDir
    if ($LASTEXITCODE -ne 0) {
        Remove-Item -Recurse -Force $VenvDir -ErrorAction SilentlyContinue
        Fail "creating the venv in $VenvDir failed"
    }
} else {
    Write-Host "Reusing the venv in $VenvDir"
}

$venvPython = Join-Path $VenvDir 'Scripts\python.exe'
if (-not (Test-Path $venvPython)) {
    Fail "$venvPython not found; delete $VenvDir and run this script again"
}

Write-Host 'Installing requirements.txt'
& $venvPython -m pip install --disable-pip-version-check -q --upgrade pip
if ($LASTEXITCODE -ne 0) { Fail 'upgrading pip failed' }
& $venvPython -m pip install --disable-pip-version-check -q -r $requirements
if ($LASTEXITCODE -ne 0) { Fail 'installing requirements.txt failed' }

# The same imports the server's startup check makes.
$check = 'import platform, pandas, matplotlib, mcp, httpx, yaml, uvicorn; matplotlib.use(''Agg''); import matplotlib.pyplot; ' +
         'print(''Python %s, pandas %s, matplotlib %s'' % (platform.python_version(), pandas.__version__, matplotlib.__version__))'
$found = & $venvPython -I -c $check
if ($LASTEXITCODE -ne 0) { Fail 'the packages do not import in the new venv' }

$resolved = (Resolve-Path $venvPython).Path
Write-Host ''
Write-Host "Ready: $found"
Write-Host 'Start the server from this folder with:'
Write-Host "  & '$resolved' -m plotserver --config plot-server.yaml"
