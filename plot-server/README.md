# mssql-plot-server

An MCP server that exposes one tool, `plot`, which charts database rows. It
never connects to a database. The rows come from a short-lived **data URL**
that an `mssql-mcp-toolkit` server mints for a stored result
(`<prefix>_data_url`). The plot server fetches the URL, draws the chart with
pandas and matplotlib, and returns it both as an MCP `image` item and as a
link the model writes into its answer as a markdown image.

Like `mssql-mcp-toolkit`, it speaks MCP over either transport: `http`, a
loopback port for clients that attach by URL (Open WebUI), or `stdio`, for a
client that launches it (Claude Desktop). Either way it fetches rows over HTTP
from the toolkit's data listener.

```
model ──► mssql-mcp-toolkit: query → handle qx4 → <prefix>_data_url(qx4) → http://127.0.0.1:8091/data/<cap>
model ──► plot server: plot(DataURL=<that URL>, Plot={"kind": "bar", ...})
              │ GET /data/<cap>?columns=…  (bearer token D + the caller's user header)
              ▼
          render worker → PNG → charts dir → https://myapp.example.com/charts/<uuid>.png
```

The design, and the reasons for it, are in [`../plot-server-plan.md`](../plot-server-plan.md).

## Setup

You need Python 3.11 or later. The setup scripts build a venv from
`requirements.txt`, check that everything imports, and print the command that
starts the server. Each takes an optional venv folder (default: `plot-venv`
beside the script):

```powershell
.\setup-venv.ps1 C:\mcp-plot\venv     # Windows
```

```bash
./setup-venv.sh ~/mcp-plot             # Linux, macOS
```

Then copy `plot-server.example.yaml` to `plot-server.yaml`, edit it, and start
the server from this folder (or from anywhere, with this folder on
`PYTHONPATH`):

```powershell
C:\mcp-plot\venv\Scripts\python.exe -m plotserver --config plot-server.yaml
```

At startup the server checks the config, starts the render workers, and logs
what it found:

```
render workers: 2 x Python 3.12.7, pandas 3.1.1, matplotlib 3.11.2 (C:\mcp-plot\venv\Scripts\python.exe)
listening for MCP over HTTP on http://127.0.0.1:8095/mcp
serving charts on http://127.0.0.1:8096/charts/ from D:\mcp\charts
```

Any problem stops startup with a message naming the key or the fix: a
non-loopback `listen`, a missing or empty token file, a token used twice,
overlapping source prefixes, an unwritable `charts.dir`, or a failed pandas or
matplotlib import. `--check-sources` also sends each source a request without a
token and warns unless it answers `401`, which confirms the port belongs to a
data listener.

## Configuration

All keys, with defaults, are in [`plot-server.example.yaml`](plot-server.example.yaml).

| Key | Default | Meaning |
| --- | --- | --- |
| `transport` | `http` | `http` (listen on `listen`) or `stdio` (talk over standard streams to the client that launched the process). The `--transport` flag overrides it |
| `listen` | *(required under http)* | Loopback `host:port` of the MCP endpoint (`/mcp`). An error under stdio |
| `auth_token_file` | *(required under http)* | Token P. Every request must carry `Authorization: Bearer <P>`. An error under stdio |
| `user_header` | *(none)* | HTTP only: header holding the caller's user id (`X-OpenWebUI-User-Id`). When set, a call without it is refused |
| `stateless` | `false` | HTTP only: serve streamable HTTP without sessions |
| `sources[].name` | *(required)* | A name for the source, used in `#src=` and log lines |
| `sources[].prefix` | *(required)* | `http(s)://host:port/path/`: where that server's data URLs start (its `--data-addr`, or `--data-url-base`) |
| `sources[].token_file` | *(required)* | Token D, the same as that server's `--data-auth-token-file` |
| `sources[].forward_user_header` | *(required with `user_header`)* | Header name the user id is sent under on the fetch, i.e. that server's `--user-header` |
| `fetch.connect_timeout`, `fetch.read_timeout` | `5s`, `30s` | Fetch timeouts |
| `fetch.max_response_bytes` | `33554432` | Largest data response, counted while reading |
| `charts.dir` | *(required)* | Folder each chart is written to as `<uuid>.png` |
| `charts.url` | *(required)* | Link put in replies, with `{file}` (`<uuid>.png`) or `{id}` (`<uuid>`) |
| `charts.listen` | *(none)* | Loopback `host:port` serving `/charts/<uuid>.png` from `charts.dir`, for a reverse proxy |
| `charts.return_image` | `true` | Also return the PNG as an MCP `image` item |
| `charts.retention` | `0` | Delete charts older than this (e.g. `90d`). `0` keeps them forever |
| `render.workers` | `2` | Render processes |
| `render.timeout` | `30s` | A chart that takes longer kills its worker, which is replaced |
| `render.max_memory` | `1073741824` | Per-worker address-space cap on Linux and macOS (none on Windows). `0` = none |

Durations take `ms`, `s`, `m`, `h` or `d`. Relative paths are read from the
config file's folder.

## The `plot` tool

| Argument | Meaning |
| --- | --- |
| `DataURL` | A URL from `<prefix>_data_url` (required) |
| `Plot` | pandas `DataFrame.plot` keywords (required): `kind`, `x`, `y`, `by`, `c`, `s`, `stacked`, `bins`, `gridsize`, `title`, `xlabel`, `ylabel`, `legend`, `grid`, `logx`, `logy`, `rot`, `xlim`, `ylim`, `figsize`, `color`, `colormap`, `style` |
| `Pivot` | `pivot_table` keywords applied before plotting: `index`, `values` (required), `columns`, `aggfunc` (`sum`, `mean`, `count`, `min`, `max`, `median`, `nunique`), `fill_value` |
| `OrderBy` | `Col [DESC], ...`, applied before the pivot |
| `AllowPartial` | Chart a truncated result anyway |

The keywords, their ranges and the caps are those of the `plot` branch: up to
60 categories, 20 pie wedges, 20 series, 100,000 points and 1600 × 1000 px, and
a PNG of at most 2 MiB. Anything else is refused by name. `Plot` and `Pivot` may
also be sent as JSON strings.

A call goes through these steps:

1. Every keyword and value is checked, with no network call, so a bad keyword
   costs nothing.
2. The URL is checked against `sources` (see Security below).
3. Only the columns the call names are fetched (`?columns=`). An unknown column
   comes back as an error that lists the result's columns. A column whose name
   holds a comma cannot be asked for by name, so every column is fetched.
4. A truncated result is refused unless `AllowPartial` is set.
5. The chart is drawn in a worker process, written to `charts.dir`, and
   returned.

The reply holds an `image` item (unless `return_image: false`), a text summary
ending in the exact markdown to write, and a `resource_link`. Its structured
output is `{tool, handle, id, url, kind, series, categories, points, x_range,
y_range, notes}`.

## Open WebUI

- Register this server and each `mssql-mcp-toolkit` server as MCP (streamable
  HTTP) tool servers, each with its own bearer token. Turn on user-info header
  forwarding for all of them, so each one receives `X-OpenWebUI-User-Id`.
- `user_header`, each source's `forward_user_header`, and `--user-header` on
  the toolkit servers must name the same header.
- System prompt line:

  ```
  To chart data from the database: get the result's handle, call <prefix>_data_url
  with it, then call plot with that DataURL and the keyword arguments you would
  pass to pandas DataFrame.plot (kind, x, y, title, ...). For per-group series,
  add Pivot (index, columns, values, aggfunc). Aggregate or filter with the
  operator tools first. Show the chart by writing the markdown image the plot
  tool gives you. Never write plotting code and never copy rows into a chart.
  ```

## Claude Desktop on Windows

Claude Desktop launches both servers itself and talks to each over stdio. They
start when it starts and stop when it quits. Only the rows travel over HTTP:
the plot server fetches them from the data listener that `mssql-mcp-toolkit`
opens on loopback beside its stdio session.

```
Claude Desktop ──stdio──► mssql-mcp-toolkit.exe ──── data listener 127.0.0.1:8091
      │                                                   ▲
      └──────stdio──► python -m plotserver ───GET /data/<cap> (bearer data-token)
```

**What differs from the Open WebUI setup:**

- **No MCP listeners and no MCP tokens.** Claude Desktop starts each process,
  so only it can talk to them. The one token left is the data token, which
  guards port 8091 from other local processes.
- **No user header.** Under stdio, every handle belongs to the one local user,
  and the data listener serves that user's handles.
- **Charts appear in the tool result.** Claude Desktop shows the `plot` tool's
  image item. The chart link (`http://127.0.0.1:8096/...`) opens in a browser on
  this machine while Claude Desktop is running.

### 1. Prerequisites

- Go 1.25.7 or later.
- Python 3.11 or later from python.org (not the Microsoft Store alias).

### 2. Build, and make the data token

From the `mssql-mcp-toolkit` checkout, in PowerShell:

```powershell
New-Item -ItemType Directory -Force C:\mcp, C:\mcp\charts | Out-Null

# The Go server. Copy it out of the checkout, so a rebuild there does not hit
# an .exe that Claude Desktop is running.
$env:CGO_ENABLED = "0"; go build -o mssql-mcp-toolkit.exe .
Copy-Item .\mssql-mcp-toolkit.exe C:\mcp\

# The data token, written as ASCII: a UTF-8 byte-order mark would become part
# of the token.
$b = New-Object byte[] 32
[Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($b)
[Convert]::ToBase64String($b) | Set-Content -NoNewline -Encoding ascii C:\mcp\data-token

# The plot server's venv.
Set-ExecutionPolicy -Scope Process Bypass
.\plot-server\setup-venv.ps1 C:\mcp\plot-venv
```

### 3. Configure the plot server

Create `C:\mcp\plot-server.yaml`:

```yaml
transport: stdio

sources:
  - name: mydb
    prefix: http://127.0.0.1:8091/data/
    token_file: C:\mcp\data-token        # the same file as the Go server's --data-auth-token-file

charts:
  dir: C:\mcp\charts
  url: http://127.0.0.1:8096/charts/{file}
  listen: 127.0.0.1:8096                 # optional: serve the chart links locally
  return_image: true
  retention: 30d

render:
  workers: 2
  timeout: 30s
```

Under stdio, `listen`, `auth_token_file`, `user_header` and `stateless` are
errors, as `--http-*` flags are under the Go server's stdio mode.

### 4. Check that both start (optional)

Each command below starts a server, which then waits for a client on stdin.
Check its startup lines, then press `Ctrl+C`.

```powershell
C:\mcp\mssql-mcp-toolkit.exe --tool-prefix=sales --read-only `
  --conn-string="server=localhost;database=YourDb;trusted_connection=yes" `
  --data-addr=127.0.0.1:8091 --data-auth-token-file=C:\mcp\data-token --data-plot-tool=plot
# expect: listening for data URL fetches on http://127.0.0.1:8091

$env:PYTHONPATH = "C:\Users\albert.kennis\projects\mssql-mcp-toolkit\plot-server"
C:\mcp\plot-venv\Scripts\python.exe -m plotserver --config C:\mcp\plot-server.yaml
# expect: render workers: 2 x Python ..., then: serving MCP over stdio
```

### 5. Connect Claude Desktop

1. Open **Settings → Developer → Edit Config**. The file is
   `%APPDATA%\Claude\claude_desktop_config.json`.
2. Add the two servers below. Change `sales`, the connection string and the
   checkout path to your own; add `--query-tools=...` if you use a tool file.

```json
{
  "mcpServers": {
    "mydb": {
      "command": "C:\\mcp\\mssql-mcp-toolkit.exe",
      "args": [
        "--tool-prefix=sales",
        "--read-only",
        "--conn-string=server=localhost;database=YourDb;trusted_connection=yes",
        "--data-addr=127.0.0.1:8091",
        "--data-auth-token-file=C:\\mcp\\data-token",
        "--data-plot-tool=plot"
      ]
    },
    "plot": {
      "command": "C:\\mcp\\plot-venv\\Scripts\\python.exe",
      "args": ["-m", "plotserver", "--config", "C:\\mcp\\plot-server.yaml"],
      "env": { "PYTHONPATH": "C:\\Users\\albert.kennis\\projects\\mssql-mcp-toolkit\\plot-server" }
    }
  }
}
```

- **Why `PYTHONPATH`:** the `plotserver` package isn't installed into the venv.
  `PYTHONPATH` tells Python where the checkout's `plot-server` folder is, since
  Claude Desktop doesn't start the process in it.
- **Transport:** `transport: stdio` in the YAML sets it. `--transport stdio` in
  `args` would do the same, and overrides the file.
- **No tokens in this file.** The data token stays in `C:\mcp\data-token`.

3. Quit Claude Desktop fully from the system tray and start it again. Both
   servers' tools should be listed: `sales_query`, `sales_show`, `sales_data_url`
   and the rest, plus `plot`.

### 6. Try it

> List enrollment per course for this year, then chart it as a bar chart.

The model should:

1. run a query and get a handle such as `qx4`;
2. call `sales_data_url` with it;
3. call `plot` with that `DataURL` and the `Plot` keywords.

The chart appears in the `plot` tool result, and the PNG is saved in
`C:\mcp\charts`.

### If something fails

Each server's stderr is in `%APPDATA%\Claude\logs\mcp-server-mydb.log` and
`mcp-server-plot.log`.

| Symptom | Likely cause |
| --- | --- |
| `mydb` fails to start: "is another copy of this server already running?" | Port 8091 is taken, often by a copy started by hand in step 4, or by another client (Claude Code) launching the same server. Each copy needs its own `--data-addr` port, and its own source in the plot server's YAML |
| `plot` fails to start: "No module named plotserver" | `PYTHONPATH` doesn't point at the checkout's `plot-server` folder |
| `plot` fails to start naming a config key | Fix that key in `C:\mcp\plot-server.yaml`; run step 4 to see the message |
| Plot error naming the data source's token | `token_file` in the YAML isn't the same file as `--data-auth-token-file` |
| Plot error: "unknown or expired" | The data URL is older than `--data-url-ttl` (10 minutes), or Claude Desktop restarted the Go server, which loses its handles. Ask the model to query again and call `sales_data_url` again |
| Plot error: "could not reach data source" | The `mydb` server isn't running. Check its log |
| Chart links stop opening | The chart listener stops when Claude Desktop quits; the PNGs stay in `C:\mcp\charts` |

## Serving the charts

Users' browsers load a chart from `charts.url`. Forward only `/charts/` to the
chart listener. nginx:

```nginx
location /charts/ {
    proxy_pass http://127.0.0.1:8096;
}
```

IIS (URL Rewrite and ARR, with proxying turned on in ARR):

```xml
<rule name="charts" stopProcessing="true">
  <match url="^charts/(.*)$" />
  <action type="Rewrite" url="http://127.0.0.1:8096/charts/{R:1}" />
</rule>
```

The listener serves only names matching
`<uuid4>.png`, with `GET` and `HEAD` only, `Content-Type: image/png`,
`X-Content-Type-Options: nosniff`, `Content-Security-Policy: default-src 'none'`
and a long private cache. Anyone with a chart's link can load it: the random
name is the only protection.

To serve the folder from your own application instead, leave `charts.listen`
out and serve the same names from `charts.dir`.

## Security

- **Outbound fetches go only to configured sources.** A URL must match a
  source's scheme, host and port exactly, and its path must start with the
  source's prefix. It is refused before any connection if:
  - it carries userinfo (`user@host`) or a query string;
  - its path holds percent-encoding, `\`, or `.`/`..` segments;
  - it has a fragment other than `src=<name>`.

  Only after a match are that source's token and the user header attached. A
  `#src=` fragment must name the source the URL matched; it never selects a
  token on its own. Redirects are not followed, proxies and `.netrc` from the
  environment are ignored, and the response must be JSON within
  `max_response_bytes`.
- **Every token has its own job.** Token P lets Open WebUI call this server.
  Token D lets this server read through a source's data route, and nothing else
  on that server. A token used twice is a startup error.
- **The data route trusts the user header because token D vouches for it.**
  That makes this server as trusted as Open WebUI for reads. The data route
  also requires the capability in the URL, which must be minted for that same
  user, so holding D is not enough to read any handle.
- **Rendering takes no model-written code.** Only allowlisted keywords reach
  pandas, LaTeX and mathtext are off (a `$` is a dollar sign), and the Agg
  backend is used. Each render runs in a worker process that is killed if it
  outlasts `render.timeout`.
- Keep `charts.dir`, the token files and the venv writable only by the account
  the server runs as.

## Tests

The tests use the standard library's `unittest` and skip what needs a package
that is not installed. From this folder:

```bash
python -m unittest discover -s tests -t .
```

| What | Needs |
| --- | --- |
| Keyword validation, config, URL policy, chart files and the chart listener, the worker pool's timeout and replacement | the standard library |
| Fetch limits and error mapping against a fake data server, the tool's flow with a fake renderer | `httpx` |
| Real rendering of every kind, the caps, colours, nulls, dates | `httpx`, `pandas`, `matplotlib` |
| MCP over real loopback HTTP: bearer token, rebinding guard, user header forwarded, content items | `mcp` (with `uvicorn`, `starlette`, `httpx`) |
| MCP over stdio, the server run as a subprocess (rendering faked): stdout carries only the protocol, a plot round trip | `mcp`, `httpx`, `pyyaml` |
| Against the Go server | `MSSQL_MCP_BINARY` and the `MSSQL_MCP_E2E_*` variables described in `tests/test_e2e_go.py` |

## Layout

| Path | Contents |
| --- | --- |
| `plotserver/__main__.py` | Startup: config, render workers, the http or stdio transport, the chart listener, retention |
| `plotserver/config.py` | The YAML config and its checks |
| `plotserver/sources.py` | URL policy and the fetch |
| `plotserver/validate.py` | Keyword allowlist, ranges, kind rules, reply text |
| `plotserver/frame.py` | Data JSON → columns → DataFrame |
| `plotserver/render.py` | The render function and the worker pool |
| `plotserver/charts.py` | Chart files, the chart listener, retention |
| `plotserver/tool.py` | The `plot` tool, its reply, the MCP server, bearer middleware |
| `tests/stdio_harness.py` | The real entry point with the render pool faked, for the stdio test |
