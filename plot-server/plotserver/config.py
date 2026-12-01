"""plot-server.yaml: loading and checking.

``load_config`` reads YAML (the only part that needs PyYAML) and hands the
dict to ``parse_config``, which does every check. A problem is a ConfigError
naming the key, raised at startup, when the operator is watching.
"""

from __future__ import annotations

import ipaddress
import os
import re
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import urlsplit

from .charts import check_url_template


class ConfigError(Exception):
    pass


@dataclass
class Source:
    name: str
    prefix: str          # normalised: scheme://host:port/path/
    scheme: str
    host: str
    port: int
    path: str
    token: str = field(repr=False)
    forward_user_header: str = ""


# The two ways a client reaches this server, as for mssql-mcp-toolkit's
# --transport: "http" listens on a loopback port for clients that attach by
# URL (Open WebUI), "stdio" talks over standard streams to the one client that
# launched the process (Claude Desktop). Either way, rows are fetched from the
# sources over HTTP.
TRANSPORTS = ("http", "stdio")

# The keys that configure the MCP listener, which a stdio server does not have.
HTTP_ONLY_KEYS = ("listen", "auth_token_file", "user_header", "stateless")


@dataclass
class Config:
    transport: str = "http"
    listen_host: str = ""
    listen_port: int = 0
    token: str = field(default="", repr=False)
    user_header: str = ""
    stateless: bool = False
    sources: list[Source] = field(default_factory=list)
    connect_timeout: float = 5.0
    read_timeout: float = 30.0
    max_response_bytes: int = 32 << 20
    charts_dir: str = ""
    charts_url: str = ""
    charts_listen: tuple[str, int] | None = None
    return_image: bool = True
    retention: float = 0.0
    workers: int = 2
    render_timeout: float = 30.0
    max_memory: int = 1 << 30


_DURATION = re.compile(r"^\s*(\d+(?:\.\d+)?)\s*(ms|s|m|h|d)\s*$")
_UNITS = {"ms": 0.001, "s": 1, "m": 60, "h": 3600, "d": 86400}
_HEADER = re.compile(r"^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")


def parse_duration(v: Any, key: str, allow_zero: bool = False) -> float:
    if isinstance(v, bool):
        raise ConfigError("%s must be a duration such as 30s, 10m or 90d" % key)
    if isinstance(v, (int, float)):
        secs = float(v)
    elif isinstance(v, str):
        m = _DURATION.match(v)
        if not m:
            if v.strip() == "0":
                secs = 0.0
            else:
                raise ConfigError("%s must be a duration such as 30s, 10m or 90d, got %r" % (key, v))
        else:
            secs = float(m.group(1)) * _UNITS[m.group(2)]
    else:
        raise ConfigError("%s must be a duration such as 30s, 10m or 90d" % key)
    if secs < 0 or (secs == 0 and not allow_zero):
        raise ConfigError("%s must be positive, got %r" % (key, v))
    return secs


def parse_listen(v: Any, key: str) -> tuple[str, int]:
    """host:port, where host must be loopback."""
    if not isinstance(v, str) or not v.strip():
        raise ConfigError("%s must be host:port, such as 127.0.0.1:8095" % key)
    s = v.strip()
    if s.startswith("["):
        host, _, rest = s[1:].partition("]")
        port_s = rest[1:] if rest.startswith(":") else ""
    else:
        host, _, port_s = s.rpartition(":")
    if not host or not port_s.isdigit() or int(port_s) > 65535:
        raise ConfigError("%s must be host:port, such as 127.0.0.1:8095, got %r" % (key, v))
    if not is_loopback(host):
        raise ConfigError("%s must be a loopback address (127.0.0.1, ::1 or localhost), got %r: this server is not meant to be reached from other hosts; put a reverse proxy in front of the chart listener instead" % (key, v))
    return host, int(port_s)


def is_loopback(host: str) -> bool:
    if host.lower() == "localhost":
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


def read_token(path: Any, key: str, base: str) -> str:
    if not isinstance(path, str) or not path.strip():
        raise ConfigError("%s is required: a file holding a bearer token" % key)
    p = path if os.path.isabs(path) else os.path.join(base, path)
    try:
        with open(p, encoding="utf-8") as f:
            token = f.read().strip()
    except OSError as e:
        raise ConfigError("%s: %s" % (key, e)) from None
    if not token:
        raise ConfigError("%s: %s is empty" % (key, p))
    if any(c in token for c in " \t\r\n"):
        raise ConfigError("%s: the token in %s contains whitespace; it must be a single line with no spaces" % (key, p))
    return token


def parse_prefix(v: Any, key: str) -> tuple[str, str, int, str]:
    """(scheme, host, port, path) of a source prefix."""
    if not isinstance(v, str) or not v.strip():
        raise ConfigError("%s is required: the URL prefix data URLs start with, e.g. http://127.0.0.1:8091/data/" % key)
    parts = urlsplit(v.strip())
    scheme = parts.scheme.lower()
    if scheme not in ("http", "https") or not parts.hostname:
        raise ConfigError("%s must be an absolute http(s):// URL, got %r" % (key, v))
    if parts.username is not None or parts.password is not None:
        raise ConfigError("%s must not carry a user name or password, got %r" % (key, v))
    if parts.query or parts.fragment or "?" in v or "#" in v:
        raise ConfigError("%s must not contain a query or fragment, got %r" % (key, v))
    if not parts.path.endswith("/"):
        raise ConfigError("%s must end with /, got %r" % (key, v))
    try:
        port = parts.port or (443 if scheme == "https" else 80)
    except ValueError:
        raise ConfigError("%s has an invalid port, got %r" % (key, v)) from None
    return scheme, parts.hostname.lower(), port, parts.path


def _bool(v: Any, key: str, default: bool) -> bool:
    if v is None:
        return default
    if not isinstance(v, bool):
        raise ConfigError("%s must be true or false" % key)
    return v


def _int(v: Any, key: str, default: int, lo: int, hi: int) -> int:
    if v is None:
        return default
    if isinstance(v, bool) or not isinstance(v, int) or v < lo or v > hi:
        raise ConfigError("%s must be a whole number %d-%d, got %r" % (key, lo, hi, v))
    return v


def _section(raw: dict, key: str) -> dict:
    v = raw.get(key)
    if v is None:
        return {}
    if not isinstance(v, dict):
        raise ConfigError("%s must be a mapping" % key)
    return v


def _known(d: dict, keys: set[str], where: str):
    extra = sorted(set(d) - keys)
    if extra:
        raise ConfigError("%s: unknown key(s) %s; the known keys are %s" % (where, ", ".join(extra), ", ".join(sorted(keys))))


def parse_config(raw: Any, base: str = ".", check_charts_dir: bool = True, transport: str | None = None) -> Config:
    """Every check on a loaded config. base resolves relative file paths
    (the config file's folder). transport, when given (the --transport
    flag), overrides the config's own."""
    if not isinstance(raw, dict):
        raise ConfigError("the config must be a mapping")
    _known(raw, {"transport", "listen", "auth_token_file", "user_header", "stateless", "sources", "fetch", "charts", "render"}, "config")
    mode = transport if transport is not None else (raw.get("transport") or "http")
    if not isinstance(mode, str) or mode.strip().lower() not in TRANSPORTS:
        raise ConfigError("transport must be http or stdio, got %r" % mode)
    mode = mode.strip().lower()
    if mode == "stdio":
        # As mssql-mcp-toolkit does with its --http-* flags: a setting for a
        # listener that does not exist is an error, not silently ignored.
        for key in HTTP_ONLY_KEYS:
            if raw.get(key) not in (None, ""):
                raise ConfigError("%s applies to transport http only: a stdio server talks over its standard streams and listens on nothing; remove it" % key)
        cfg = Config(transport="stdio")
    else:
        host, port = parse_listen(raw.get("listen"), "listen")
        cfg = Config(transport="http", listen_host=host, listen_port=port,
                     token=read_token(raw.get("auth_token_file"), "auth_token_file", base))

    uh = raw.get("user_header") or ""
    if uh and (not isinstance(uh, str) or not _HEADER.match(uh)):
        raise ConfigError("user_header must be an HTTP header name, got %r" % uh)
    cfg.user_header = uh
    cfg.stateless = _bool(raw.get("stateless"), "stateless", False)

    sources = raw.get("sources")
    if not isinstance(sources, list) or not sources:
        raise ConfigError("sources must list at least one data source (name, prefix, token_file)")
    names: set[str] = set()
    for i, s in enumerate(sources):
        where = "sources[%d]" % i
        if not isinstance(s, dict):
            raise ConfigError("%s must be a mapping" % where)
        _known(s, {"name", "prefix", "token_file", "forward_user_header"}, where)
        name = s.get("name")
        if not isinstance(name, str) or not re.match(r"^[A-Za-z0-9_.-]{1,64}$", name):
            raise ConfigError("%s.name must be 1-64 letters, digits, '_', '.' or '-', got %r" % (where, name))
        if name in names:
            raise ConfigError("%s.name %r is used twice" % (where, name))
        names.add(name)
        scheme, shost, sport, spath = parse_prefix(s.get("prefix"), where + ".prefix")
        fwd = s.get("forward_user_header") or ""
        if fwd and (not isinstance(fwd, str) or not _HEADER.match(fwd)):
            raise ConfigError("%s.forward_user_header must be an HTTP header name, got %r" % (where, fwd))
        if cfg.user_header and not fwd:
            raise ConfigError("%s.forward_user_header is required when user_header is set: the data route matches each URL to the user it was made for" % where)
        if fwd and not cfg.user_header:
            raise ConfigError("%s.forward_user_header needs user_header: without it there is no user to forward" % where)
        prefix = "%s://%s:%d%s" % (scheme, shost if ":" not in shost else "[%s]" % shost, sport, spath)
        src = Source(name=name, prefix=prefix, scheme=scheme, host=shost, port=sport, path=spath,
                     token=read_token(s.get("token_file"), where + ".token_file", base), forward_user_header=fwd)
        for other in cfg.sources:
            if (other.scheme, other.host, other.port) == (scheme, shost, sport) and (
                    other.path.startswith(spath) or spath.startswith(other.path)):
                raise ConfigError("%s.prefix %s overlaps source %s (%s); a URL must match one source only" % (where, prefix, other.name, other.prefix))
        cfg.sources.append(src)

    tokens = ([("auth_token_file", cfg.token)] if cfg.token else []) + [("sources %s token_file" % s.name, s.token) for s in cfg.sources]
    seen: dict[str, str] = {}
    for where, tok in tokens:
        if tok in seen:
            raise ConfigError("%s holds the same token as %s; give each its own, so one leaked token opens one door" % (where, seen[tok]))
        seen[tok] = where

    fetch = _section(raw, "fetch")
    _known(fetch, {"connect_timeout", "read_timeout", "max_response_bytes"}, "fetch")
    if "connect_timeout" in fetch:
        cfg.connect_timeout = parse_duration(fetch["connect_timeout"], "fetch.connect_timeout")
    if "read_timeout" in fetch:
        cfg.read_timeout = parse_duration(fetch["read_timeout"], "fetch.read_timeout")
    cfg.max_response_bytes = _int(fetch.get("max_response_bytes"), "fetch.max_response_bytes", cfg.max_response_bytes, 1024, 1 << 31)

    charts = _section(raw, "charts")
    _known(charts, {"dir", "url", "listen", "return_image", "retention"}, "charts")
    d = charts.get("dir")
    if not isinstance(d, str) or not d.strip():
        raise ConfigError("charts.dir is required: the folder each chart is written to as <uuid>.png")
    d = d if os.path.isabs(d) else os.path.join(base, d)
    if check_charts_dir:
        from .charts import check_dir
        try:
            d = check_dir(d)
        except ValueError as e:
            raise ConfigError(str(e)) from None
    cfg.charts_dir = d
    try:
        cfg.charts_url = check_url_template(charts.get("url") or "")
    except ValueError as e:
        raise ConfigError(str(e)) from None
    if charts.get("listen") is not None:
        cfg.charts_listen = parse_listen(charts["listen"], "charts.listen")
        if cfg.transport == "http" and cfg.charts_listen == (cfg.listen_host, cfg.listen_port) and cfg.listen_port != 0:
            raise ConfigError("charts.listen must differ from listen: only the chart listener goes behind the reverse proxy")
    cfg.return_image = _bool(charts.get("return_image"), "charts.return_image", True)
    if "retention" in charts:
        cfg.retention = parse_duration(charts["retention"], "charts.retention", allow_zero=True)

    render = _section(raw, "render")
    _known(render, {"workers", "timeout", "max_memory"}, "render")
    cfg.workers = _int(render.get("workers"), "render.workers", 2, 1, 64)
    if "timeout" in render:
        cfg.render_timeout = parse_duration(render["timeout"], "render.timeout")
    cfg.max_memory = _int(render.get("max_memory"), "render.max_memory", cfg.max_memory, 0, 1 << 40)
    return cfg


def load_config(path: str, transport: str | None = None) -> Config:
    try:
        import yaml
    except ImportError:
        raise ConfigError("reading %s needs PyYAML: pip install -r requirements.txt" % path) from None
    try:
        with open(path, encoding="utf-8") as f:
            raw = yaml.safe_load(f)
    except OSError as e:
        raise ConfigError("%s: %s" % (path, e)) from None
    except yaml.YAMLError as e:
        raise ConfigError("%s is not valid YAML: %s" % (path, e)) from None
    return parse_config(raw, base=os.path.dirname(os.path.abspath(path)), transport=transport)
