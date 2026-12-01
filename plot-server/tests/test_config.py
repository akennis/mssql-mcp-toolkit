import os
import unittest

from plotserver.config import ConfigError, parse_config, parse_duration
from tests.helpers import HAVE_YAML, TempDir, make_config, raw_config


class ConfigTest(unittest.TestCase):
    def setUp(self):
        self.td = TempDir()

    def tearDown(self):
        self.td.cleanup()

    def test_good(self):
        cfg = make_config(self.td)
        self.assertEqual((cfg.listen_host, cfg.listen_port), ("127.0.0.1", 8095))
        self.assertEqual(cfg.token, "mcp-token")
        s = cfg.sources[0]
        self.assertEqual((s.name, s.prefix, s.token, s.forward_user_header),
                         ("wincap", "http://127.0.0.1:8091/data/", "data-token", "X-OpenWebUI-User-Id"))
        self.assertEqual(cfg.workers, 2)
        self.assertEqual(cfg.render_timeout, 30)
        self.assertTrue(cfg.return_image)
        self.assertEqual(cfg.retention, 0)
        self.assertTrue(os.path.isabs(cfg.charts_dir))
        self.assertNotIn("data-token", repr(s))

    def refuse(self, want, **over):
        with self.assertRaises(ConfigError) as cm:
            make_config(self.td, **over)
        self.assertIn(want, str(cm.exception))

    def test_refusals(self):
        self.refuse("must be a loopback address", listen="0.0.0.0:8095")
        self.refuse("must be host:port", listen="8095")
        self.refuse("unknown key(s) bogus", bogus=1)
        self.refuse("sources must list at least one", sources=[])
        good_src = raw_config(self.td)["sources"][0]
        self.refuse("must end with /", sources=[dict(good_src, prefix="http://127.0.0.1:8091/data")])
        self.refuse("must not contain a query or fragment", sources=[dict(good_src, prefix="http://127.0.0.1:8091/data/?a=1")])
        self.refuse("absolute http(s)", sources=[dict(good_src, prefix="file:///etc/")])
        self.refuse("user name or password", sources=[dict(good_src, prefix="http://u:p@127.0.0.1:8091/data/")])
        self.refuse("forward_user_header is required", sources=[{k: v for k, v in good_src.items() if k != "forward_user_header"}])
        self.td.write("d2", "other-token")
        self.refuse("overlaps source wincap", sources=[good_src, dict(good_src, name="b", prefix="http://127.0.0.1:8091/data/x/", token_file="d2")])
        self.refuse("is used twice", sources=[good_src, dict(good_src, prefix="http://127.0.0.1:9999/data/", token_file="d2")])
        self.td.write("same", "mcp-token")
        self.refuse("holds the same token as auth_token_file", sources=[dict(good_src, token_file="same")])
        self.td.write("empty", "  \n")
        self.refuse("is empty", auth_token_file="empty")
        self.td.write("spaced", "a b")
        self.refuse("contains whitespace", auth_token_file="spaced")
        self.refuse("No such file", auth_token_file="missing")
        self.refuse("charts.dir", charts={"url": "https://x/{file}"})
        self.refuse("does not exist", charts={"dir": "nope", "url": "https://x/{file}"})
        self.refuse("must contain {file}", charts={"dir": "charts", "url": "https://x/chart.png"})
        self.refuse("absolute http(s)", charts={"dir": "charts", "url": "/charts/{file}"})
        self.refuse("must be a loopback", charts={"dir": "charts", "url": "https://x/{file}", "listen": "10.0.0.1:80"})
        self.refuse("must differ from listen", charts={"dir": "charts", "url": "https://x/{file}", "listen": "127.0.0.1:8095"})
        self.refuse("render.workers must be", render={"workers": 0})
        self.refuse("render.timeout must be positive", render={"timeout": "0s"})
        self.refuse("duration", fetch={"read_timeout": "soon"})

    def test_two_sources_and_options(self):
        good_src = raw_config(self.td)["sources"][0]
        self.td.write("d2", "other-token")
        cfg = make_config(self.td, sources=[good_src, dict(good_src, name="sis", prefix="http://127.0.0.1:8093/data/", token_file="d2")],
                          charts={"dir": "charts", "url": "https://x/{id}", "listen": "127.0.0.1:8096", "return_image": False, "retention": "90d"},
                          render={"workers": 3, "timeout": "1m", "max_memory": 0}, fetch={"max_response_bytes": 4096})
        self.assertEqual([s.name for s in cfg.sources], ["wincap", "sis"])
        self.assertEqual(cfg.charts_listen, ("127.0.0.1", 8096))
        self.assertFalse(cfg.return_image)
        self.assertEqual(cfg.retention, 90 * 86400)
        self.assertEqual((cfg.workers, cfg.render_timeout, cfg.max_memory, cfg.max_response_bytes), (3, 60, 0, 4096))

    def test_no_user_header(self):
        raw = raw_config(self.td)
        raw.pop("user_header")
        raw["sources"][0].pop("forward_user_header")
        cfg = parse_config(raw, base=self.td.path)
        self.assertEqual(cfg.user_header, "")

    def stdio_raw(self):
        raw = raw_config(self.td)
        for k in ("listen", "auth_token_file", "user_header"):
            raw.pop(k)
        raw["sources"][0].pop("forward_user_header")
        raw["transport"] = "stdio"
        return raw

    def test_stdio(self):
        cfg = parse_config(self.stdio_raw(), base=self.td.path)
        self.assertEqual((cfg.transport, cfg.listen_host, cfg.listen_port, cfg.token, cfg.user_header), ("stdio", "", 0, "", ""))
        # A chart listener still works beside stdio.
        raw = self.stdio_raw()
        raw["charts"]["listen"] = "127.0.0.1:8096"
        self.assertEqual(parse_config(raw, base=self.td.path).charts_listen, ("127.0.0.1", 8096))

    def test_stdio_refuses_listener_keys(self):
        for key, value in (("listen", "127.0.0.1:8095"), ("auth_token_file", "mcp-token"),
                           ("user_header", "X-User"), ("stateless", True)):
            raw = self.stdio_raw()
            raw[key] = value
            with self.assertRaises(ConfigError) as cm:
                parse_config(raw, base=self.td.path)
            self.assertIn("%s applies to transport http only" % key, str(cm.exception))

    def test_transport_override(self):
        # The flag beats the file, both ways.
        raw = self.stdio_raw()
        raw["transport"] = "http"
        self.assertEqual(parse_config(raw, base=self.td.path, transport="stdio").transport, "stdio")
        self.assertEqual(make_config(self.td).transport, "http")
        with self.assertRaises(ConfigError) as cm:
            parse_config(raw_config(self.td), base=self.td.path, transport="stdio")
        self.assertIn("applies to transport http only", str(cm.exception))
        with self.assertRaises(ConfigError) as cm:
            make_config(self.td, transport="carrier-pigeon")
        self.assertIn("transport must be http or stdio", str(cm.exception))

    def test_durations(self):
        self.assertEqual(parse_duration("500ms", "k"), 0.5)
        self.assertEqual(parse_duration("10m", "k"), 600)
        self.assertEqual(parse_duration(0, "k", allow_zero=True), 0)
        with self.assertRaises(ConfigError):
            parse_duration("-1s", "k")


@unittest.skipUnless(HAVE_YAML, "PyYAML is not installed")
class ExampleConfigTest(unittest.TestCase):
    def test_example_loads(self):
        """plot-server.example.yaml stays loadable (with its paths swapped for
        temporary ones)."""
        import yaml
        here = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
        with open(os.path.join(here, "plot-server.example.yaml"), encoding="utf-8") as f:
            raw = yaml.safe_load(f)
        td = TempDir()
        try:
            raw["auth_token_file"] = td.write("p", "p-token")
            for i, s in enumerate(raw["sources"]):
                s["token_file"] = td.write("d%d" % i, "d-token-%d" % i)
            raw["charts"]["dir"] = td.path
            cfg = parse_config(raw, base=td.path)
            self.assertGreaterEqual(len(cfg.sources), 1)
        finally:
            td.cleanup()


if __name__ == "__main__":
    unittest.main()
