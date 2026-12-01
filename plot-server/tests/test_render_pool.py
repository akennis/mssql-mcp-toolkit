"""The render worker pool: real spawned processes. The timeout, replacement
and concurrency tests need only the standard library; the import check and
a real render need pandas and matplotlib."""

import asyncio
import time
import unittest

from plotserver import render
from tests.helpers import HAVE_MPL, class_data


class PoolTest(unittest.TestCase):
    def test_timeout_kills_and_replaces_the_worker(self):
        pool = render.RenderPool(workers=1, timeout=2.0)
        pool.start_slots()
        try:
            async def go():
                # Warm the worker first: a spawned process takes a moment to start.
                await pool.call(render.worker_sleep, 0)
                with self.assertRaises(render.RenderTimeout):
                    await pool.call(render.worker_sleep, 30)
                # The replacement answers.
                return await pool.call(render.worker_sleep, 0)
            self.assertEqual(asyncio.run(go()), {"error": "slept"})
        finally:
            pool.close()

    def test_render_reports_a_timeout_as_an_error(self):
        pool = render.RenderPool(workers=1, timeout=0.5)
        pool.start_slots()
        try:
            async def go():
                orig = render.worker_render
                render.worker_render = render.worker_sleep  # the pool looks it up at call time
                try:
                    return await pool.render(30)
                finally:
                    render.worker_render = orig
            got = asyncio.run(go())
            self.assertEqual(got, {"error": "the chart took longer than 0.5s; narrow the data or simplify the chart"})
        finally:
            pool.close()

    def test_two_workers_share_the_calls(self):
        pool = render.RenderPool(workers=2, timeout=30.0)
        pool.start_slots()
        try:
            async def go():
                await asyncio.gather(pool.call(render.worker_sleep, 0), pool.call(render.worker_sleep, 0))
                t0 = time.monotonic()
                await asyncio.gather(*[pool.call(render.worker_sleep, 1.0) for _ in range(4)])
                return time.monotonic() - t0
            took = asyncio.run(go())
            self.assertLess(took, 3.5, "4 one-second calls on 2 workers took %.1fs" % took)
            self.assertGreaterEqual(took, 1.9)
        finally:
            pool.close()

    @unittest.skipIf(HAVE_MPL, "pandas and matplotlib are installed")
    def test_start_names_the_fix_when_imports_fail(self):
        pool = render.RenderPool(workers=1, timeout=30.0)
        with self.assertRaisesRegex(RuntimeError, "cannot import pandas and matplotlib .*pip install -r requirements.txt"):
            pool.start()


@unittest.skipUnless(HAVE_MPL, "needs pandas and matplotlib")
class RealPoolTest(unittest.TestCase):
    def test_start_and_render(self):
        from plotserver.frame import columns_from_data
        from plotserver.validate import LIMITS
        pool = render.RenderPool(workers=1, timeout=120.0, max_memory=1 << 30)
        try:
            info = pool.start()
            self.assertIn("pandas", info)
            req = {"columns": columns_from_data(class_data(), ["CourseName", "EnrolledCount"]),
                   "plot": {"kind": "bar", "x": "CourseName", "y": "EnrolledCount"}, "pivot": None, "order": [],
                   "charted": ["CourseName", "EnrolledCount"], "limits": dict(LIMITS)}
            got = asyncio.run(pool.render(req))
            self.assertNotIn("error", got, got.get("error"))
            self.assertTrue(got["png"].startswith(b"\x89PNG"))
            self.assertEqual(got["summary"]["categories"], 4)
        finally:
            pool.close()


if __name__ == "__main__":
    unittest.main()
