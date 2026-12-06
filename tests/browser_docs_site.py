#!/usr/bin/env python3
"""Rendered docs-site width contract on a disposable static build.

Builds the site into a temporary directory and serves it from an ephemeral
loopback port this module owns; no proxy, dev instance or operator credential
is involved. At the capture-registry desktop viewports the docs prose must
fill the same content column as the reference tables, in both navigation
states, because a fixed prose measure leaves an empty gutter beside the text
on wide screens. The mobile single column keeps its measured baseline.
"""

import asyncio
import json
import tempfile
import threading
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from playwright.async_api import async_playwright

from scripts.build_site import build_site

from .support import require, viewport

NAV_TIMEOUT = 30000
READY_TIMEOUT = 10000
WIDTH_TOLERANCE = 2
# The measured mobile baseline: the 390px registry viewport minus the 32px
# docs gutter. Desktop prose has no pin; it matches the table column instead.
MOBILE_BASELINE = 358


class SiteHandler(SimpleHTTPRequestHandler):
    """Serve the disposable build without per-request stderr noise."""

    def log_message(self, *args):
        pass


async def bounded_evaluate(page, expression):
    """One page evaluation under the shared ready budget.

    Playwright's evaluate carries no timeout parameter, so the wait bounds
    it explicitly (the budget is Playwright milliseconds; wait_for takes
    seconds). A stalled font promise or measurement fails the run at the
    budget instead of hanging it.
    """
    return await asyncio.wait_for(page.evaluate(expression),
                                  timeout=READY_TIMEOUT / 1000)


async def measure(page):
    """One prose/heading/table width reading after the fonts settle."""
    await bounded_evaluate(page, "async () => { await document.fonts.ready; }")
    return await bounded_evaluate(page, """() => {
        const width = (selector) => {
            const el = document.querySelector(selector);
            if (!el) throw new Error('missing docs element: ' + selector);
            return el.getBoundingClientRect().width;
        };
        return {
            prose: width('.doc-content > p'),
            heading: width('.doc-content h2'),
            table: width('.table-scroll'),
        };
    }""")


def record(results, name, state, size, reading):
    """Assert the column contract and keep the measured evidence."""
    results.append({
        "viewport": name, "nav": state,
        "prose_px": round(reading["prose"], 1),
        "heading_px": round(reading["heading"], 1),
        "table_px": round(reading["table"], 1),
        "delta_px": round(abs(reading["prose"] - reading["table"]), 1),
    })
    # A vacuously narrow column would satisfy equality alone; the table fills
    # the grid column, so it must stay a majority of the viewport.
    require(reading["table"] > size["width"] / 2,
            f"{name} {state}: docs column collapsed to {reading['table']:.1f}px")
    require(abs(reading["prose"] - reading["table"]) <= WIDTH_TOLERANCE,
            f"{name} {state}: prose {reading['prose']:.1f}px does not fill the "
            f"table column {reading['table']:.1f}px")
    require(abs(reading["heading"] - reading["table"]) <= WIDTH_TOLERANCE,
            f"{name} {state}: h2 {reading['heading']:.1f}px does not fill the "
            f"table column {reading['table']:.1f}px")


async def check():
    with tempfile.TemporaryDirectory(prefix="millivolt-docs-site-") as temp:
        site = Path(temp) / "site"
        outputs = build_site(site)
        require("docs/routes.html" in outputs, "site build lacks docs/routes.html")
        server = ThreadingHTTPServer(("127.0.0.1", 0),
                                     partial(SiteHandler, directory=str(site)))
        threading.Thread(target=server.serve_forever, daemon=True).start()
        base = f"http://127.0.0.1:{server.server_port}"
        results = []
        try:
            async with async_playwright() as playwright:
                browser = await playwright.chromium.launch()
                try:
                    for name, desktop in (("explorer", True), ("desktop", True),
                                          ("mobile", False)):
                        size = viewport(name)
                        context = await browser.new_context(viewport=size,
                                                              service_workers="block")
                        errors = []
                        page = await context.new_page()
                        page.on("pageerror", lambda error: errors.append(str(error)))

                        def watch_response(response):
                            if response.status >= 400:
                                errors.append(f"HTTP {response.status}: {response.url}")

                        page.on("response", watch_response)
                        try:
                            await page.goto(base + "/docs/routes.html",
                                            wait_until="domcontentloaded",
                                            timeout=NAV_TIMEOUT)
                            # site.js wraps the reference tables at load; the
                            # scroll box is the column-filling table contract.
                            await page.wait_for_selector(".table-scroll",
                                                         timeout=READY_TIMEOUT)
                            if desktop:
                                await page.wait_for_selector(
                                    ".docs-nav-collapse", state="visible",
                                    timeout=READY_TIMEOUT)
                                record(results, name, "expanded", size,
                                       await measure(page))
                                await page.click(".docs-nav-collapse",
                                                 timeout=READY_TIMEOUT)
                                await page.wait_for_function(
                                    "() => document.documentElement.classList.contains('nav-collapsed')",
                                    timeout=READY_TIMEOUT)
                                record(results, name, "collapsed", size,
                                       await measure(page))
                                # The reveal control restores the rail: both
                                # states stay reachable by their real controls.
                                await page.click(".docs-nav-reveal",
                                                 timeout=READY_TIMEOUT)
                                await page.wait_for_function(
                                    "() => !document.documentElement.classList.contains('nav-collapsed')",
                                    timeout=READY_TIMEOUT)
                            else:
                                reading = await measure(page)
                                record(results, name, "single-column", size, reading)
                                require(abs(reading["prose"] - MOBILE_BASELINE) <= WIDTH_TOLERANCE,
                                        f"mobile prose {reading['prose']:.1f}px left the "
                                        f"{MOBILE_BASELINE}px baseline")
                                require(abs(reading["table"] - MOBILE_BASELINE) <= WIDTH_TOLERANCE,
                                        f"mobile table {reading['table']:.1f}px left the "
                                        f"{MOBILE_BASELINE}px baseline")
                            require(not errors, errors)
                        finally:
                            await context.close()
                finally:
                    await browser.close()
        finally:
            server.shutdown()
            server.server_close()
    print(json.dumps({"docs_width_checks": results}))
    print("docs-site: clean")


if __name__ == "__main__":
    asyncio.run(check())