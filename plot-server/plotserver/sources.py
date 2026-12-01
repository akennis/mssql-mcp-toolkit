"""Which URLs the plot server may fetch, and the fetch itself.

The model writes the URL, and a prompt injection in data or table metadata can
steer the model, so a URL is fetched only if it falls under a configured
source: same scheme, host and port, and a path under the source's prefix.
Only then are that source's bearer token and the forwarded user header
attached. A URL that matches no source is refused before any connection is
made, and the refusal names no token and no other source.

An optional fragment ``#src=<name>`` may name the source. It must name the
source the URL matched; it never selects a token on its own.
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass
from urllib.parse import quote, urlsplit

from .config import Config, Source
from .validate import PlotError

MAX_URL = 2048
_PATH_OK = re.compile(r"^[A-Za-z0-9/_.~-]*$")
_FRAGMENT = re.compile(r"^src=([A-Za-z0-9_.-]{1,64})$")


class UrlRefused(PlotError):
    pass


class DataError(PlotError):
    """The data route answered with an error. columns is the visible column
    list a 400 carries, when it does."""

    def __init__(self, msg: str, status: int = 0, columns: list[str] | None = None):
        super().__init__(msg)
        self.status = status
        self.columns = columns


@dataclass
class Target:
    source: Source
    url: str  # scheme://host:port/path, with no query and no fragment


def _refuse(why: str) -> UrlRefused:
    return UrlRefused("DataURL is refused: %s. Pass the URL the data_url tool returned, unchanged" % why)


def match_source(url: object, sources: list[Source]) -> Target:
    if not isinstance(url, str) or not url.strip():
        raise PlotError("missing required parameter \"DataURL\": the URL the data_url tool returned for a handle")
    url = url.strip()
    if len(url) > MAX_URL:
        raise _refuse("it is longer than %d characters" % MAX_URL)
    if any(ord(c) < 0x21 or ord(c) > 0x7E for c in url):
        raise _refuse("it contains spaces or characters a URL does not")
    if "\\" in url:
        raise _refuse("it contains a backslash")
    base, hashmark, fragment = url.partition("#")
    if "?" in base:
        raise _refuse("it has a query string")
    parts = urlsplit(base)
    scheme = parts.scheme.lower()
    if scheme not in ("http", "https"):
        raise _refuse("only http and https URLs are fetched")
    if "@" in parts.netloc:
        raise _refuse("it carries a user name or password")
    try:
        host = (parts.hostname or "").lower()
        port = parts.port or (443 if scheme == "https" else 80)
    except ValueError:
        raise _refuse("its port is not a number") from None
    path = parts.path
    if "%" in path:
        raise _refuse("its path holds percent-encoded characters")
    if not _PATH_OK.match(path):
        raise _refuse("its path holds characters a data URL does not")
    if any(seg in (".", "..") for seg in path.split("/")):
        raise _refuse("its path holds . or .. segments")
    if hashmark and fragment and not _FRAGMENT.match(fragment):
        raise _refuse("its fragment must be empty or src=<source name>")

    for s in sources:
        if (s.scheme, s.host, s.port) == (scheme, host, port) and path.startswith(s.path) and len(path) > len(s.path):
            if fragment:
                named = _FRAGMENT.match(fragment).group(1)
                if named != s.name:
                    raise _refuse("its fragment names a source the URL is not under")
            netloc = host if ":" not in host else "[%s]" % host
            return Target(source=s, url="%s://%s:%d%s" % (scheme, netloc, port, path))
    raise _refuse("it is not under any data source this plot server is configured to fetch from")


def columns_query(columns: list[str] | None) -> str:
    if columns is None:
        return ""
    return "?columns=" + quote(",".join(columns), safe=",")


async def fetch(cfg: Config, target: Target, columns: list[str] | None, user: str | None) -> dict:
    """GET the data, with the source's token and the forwarded user header.
    Redirects are not followed; the body must be JSON within the size cap."""
    import httpx

    src = target.source
    headers = {
        "Authorization": "Bearer " + src.token,
        "Accept": "application/json",
        "User-Agent": "mssql-plot-server",
    }
    if src.forward_user_header:
        if not user:
            raise PlotError("this call did not carry the %s header, so no data can be fetched for it" % (cfg.user_header or src.forward_user_header))
        headers[src.forward_user_header] = user
    url = target.url + columns_query(columns)
    timeout = httpx.Timeout(connect=cfg.connect_timeout, read=cfg.read_timeout, write=cfg.read_timeout, pool=cfg.connect_timeout)
    try:
        # trust_env=False: no proxy from the environment and no .netrc, so the
        # request goes where the URL says and carries only these headers.
        async with httpx.AsyncClient(follow_redirects=False, timeout=timeout, trust_env=False) as client:
            async with client.stream("GET", url, headers=headers) as resp:
                status = resp.status_code
                if 300 <= status < 400:
                    raise DataError("the data URL answered with a redirect (%d), which is not followed" % status, status)
                if status == 401:
                    raise DataError("data source %s refused this plot server's token (401); the operator must check that source's token_file against that server's --data-auth-token-file" % src.name, status)
                body = await _read_capped(resp, cfg.max_response_bytes)
                ctype = resp.headers.get("content-type", "").split(";")[0].strip().lower()
    except httpx.TimeoutException:
        raise DataError("data source %s did not answer in time; try again, or narrow the data first" % src.name) from None
    except httpx.HTTPError as e:
        raise DataError("could not reach data source %s: %s" % (src.name, type(e).__name__)) from None

    obj = None
    if ctype == "application/json":
        try:
            obj = json.loads(body)
        except ValueError:
            obj = None
    err = obj.get("error") if isinstance(obj, dict) and isinstance(obj.get("error"), str) else ""
    if status == 400:
        cols = obj.get("columns") if isinstance(obj, dict) and isinstance(obj.get("columns"), list) else None
        raise DataError("the data URL refused the request: %s" % (err or "400 Bad Request"), status,
                        [c for c in cols if isinstance(c, str)] if cols is not None else None)
    if status in (403, 404, 410):
        raise DataError("this data URL is unknown or expired%s; call the data_url tool again for a fresh URL"
                        % ((": " + err) if err else ""), status)
    if status != 200:
        raise DataError("data source %s answered %d%s" % (src.name, status, (": " + err) if err else ""), status)
    if ctype != "application/json":
        raise DataError("data source %s answered with %s, not JSON" % (src.name, ctype or "no content type"), status)
    if not isinstance(obj, dict) or not isinstance(obj.get("columns"), list) or not isinstance(obj.get("rows"), list):
        raise DataError("data source %s returned JSON that is not a data result (columns and rows)" % src.name, status)
    return obj


async def _read_capped(resp, cap: int) -> bytes:
    """The body, counted while streaming rather than trusted from
    Content-Length, refused past cap."""
    declared = resp.headers.get("content-length")
    if declared and declared.isdigit() and int(declared) > cap:
        raise DataError("the data is %s bytes, more than the %d allowed; narrow the result first (filter, group_aggregate, sort_limit)" % (declared, cap), resp.status_code)
    buf = bytearray()
    async for chunk in resp.aiter_bytes():
        buf += chunk
        if len(buf) > cap:
            raise DataError("the data is more than the %d bytes allowed; narrow the result first (filter, group_aggregate, sort_limit)" % cap, resp.status_code)
    return bytes(buf)


async def probe(cfg: Config) -> list[str]:
    """--check-sources: a HEAD to each source's prefix without a token, which
    a data listener answers 401. Returns a warning per source that did not."""
    import httpx

    warnings = []
    async with httpx.AsyncClient(follow_redirects=False, timeout=cfg.connect_timeout, trust_env=False) as client:
        for s in cfg.sources:
            try:
                r = await client.head(s.prefix + "probe")
                if r.status_code != 401:
                    warnings.append("source %s (%s) answered %d to a request without a token, not 401; is it a data listener?" % (s.name, s.prefix, r.status_code))
            except httpx.HTTPError as e:
                warnings.append("source %s (%s) is not reachable: %s" % (s.name, s.prefix, type(e).__name__))
    return warnings
