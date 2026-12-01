"""python -m tests.stdio_harness <plotserver args>

Runs the real plotserver entry point with the render pool faked, so the stdio
transport can be tested end to end as a subprocess without matplotlib.
"""

import os
import sys

from plotserver import render
from tests.helpers import tiny_png


class FakeRenderPool:
    def __init__(self, *args, **kwargs):
        pass

    def start(self, *args, **kwargs):
        return {"python": "test", "pandas": "fake", "matplotlib": "fake"}

    async def render(self, req):
        return {"png": tiny_png(), "summary": {"series": ["EnrolledCount"], "categories": 4,
                                                "y_range": ["0", "31"], "ylabel": ""}}

    def close(self):
        pass


if __name__ == "__main__":
    render.RenderPool = FakeRenderPool
    os.environ.setdefault("MPLBACKEND", "Agg")
    from plotserver.__main__ import main
    sys.exit(main(sys.argv[1:]))
