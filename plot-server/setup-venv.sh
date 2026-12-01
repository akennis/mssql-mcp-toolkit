#!/bin/sh
# Builds the Python venv the plot server (plotserver) runs in.
#
# Creates a venv with the python on PATH (python3, else python), installs
# requirements.txt into it, checks that the server's packages import, and
# prints the command that starts the server. Running it again on an
# existing venv reinstalls the pinned versions.
#
# Usage: ./setup-venv.sh [venv-dir]    (default: plot-venv beside this script)

set -eu

fail() {
    echo "error: $*" >&2
    exit 1
}

script_dir=$(cd "$(dirname "$0")" && pwd)
venv_dir=${1:-"$script_dir/plot-venv"}
requirements="$script_dir/requirements.txt"

[ -f "$requirements" ] || fail "$requirements not found; run this script from the plot-server folder of the mssql-mcp-toolkit checkout"

if command -v python3 >/dev/null 2>&1; then
    python=$(command -v python3)
elif command -v python >/dev/null 2>&1; then
    python=$(command -v python)
else
    fail "no python3 or python on PATH; install Python 3.11 or later, or put it on PATH"
fi

# The pinned pandas needs Python 3.11 or later.
version=$("$python" -c 'import sys; print("%d.%d.%d" % sys.version_info[:3])') || fail "$python did not run"
"$python" -c 'import sys; sys.exit(0 if sys.version_info >= (3, 11) else 1)' ||
    fail "$python is Python $version; requirements.txt needs 3.11 or later"
echo "Using Python $version ($python)"

if [ ! -d "$venv_dir" ]; then
    echo "Creating venv in $venv_dir"
    if ! "$python" -m venv "$venv_dir"; then
        rm -rf "$venv_dir"
        fail "creating the venv failed; on Debian and Ubuntu, install the venv module first (sudo apt install python3-venv)"
    fi
else
    echo "Reusing the venv in $venv_dir"
fi

venv_python="$venv_dir/bin/python"
[ -x "$venv_python" ] || fail "$venv_python not found; delete $venv_dir and run this script again"

echo "Installing requirements.txt"
"$venv_python" -m pip install --disable-pip-version-check -q --upgrade pip || fail "upgrading pip failed"
"$venv_python" -m pip install --disable-pip-version-check -q -r "$requirements" || fail "installing requirements.txt failed"

# The same imports the server's startup check makes.
found=$("$venv_python" -I -c 'import platform, pandas, matplotlib, mcp, httpx, yaml, uvicorn; matplotlib.use("Agg"); import matplotlib.pyplot; print("Python %s, pandas %s, matplotlib %s" % (platform.python_version(), pandas.__version__, matplotlib.__version__))') ||
    fail "the packages do not import in the new venv"

resolved=$(cd "$(dirname "$venv_python")" && pwd)/python
echo
echo "Ready: $found"
echo "Start the server from this folder with:"
echo "  $resolved -m plotserver --config plot-server.yaml"
