#!/usr/bin/env python3
"""Regression check: the panel boots its theme and font under the real CSP.

v0.9.13 shipped a boot block written as an inline <script>; the app sends
`default-src 'self'` with no 'unsafe-inline' (internal/app/app.go), so the
webview silently dropped it and every launch fell back to the CSS default
typeface while Settings still showed Space Grotesk selected. This serves the
real web/ bundle behind the production CSP header and asserts the <html>
element carries the boot attributes, which only happens if the external
boot.js actually ran.

  python3 scripts/boot_font_e2e.py
"""
from __future__ import annotations

import re
import subprocess
import threading
import http.server
import socketserver
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
WEB = ROOT / "web"
CHROME = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"

# Keep in sync with securityHeaders() in internal/app/app.go.
CSP = "default-src 'self'; style-src 'self' 'unsafe-inline'; " \
      "img-src 'self' data: https://*.googleusercontent.com; connect-src 'self'"


class H(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=str(WEB), **kw)

    def log_message(self, *_a):
        pass

    def end_headers(self):
        self.send_header("Content-Security-Policy", CSP)
        super().end_headers()

    def do_GET(self):  # noqa: N802
        path = self.path.split("?")[0]
        if path == "/api/update":
            return self._json({"current": "0.9.14", "latest": "0.9.14",
                               "available": False, "state": "idle",
                               "progress": 0, "can_apply": False})
        if path == "/api/settings":
            return self._json({"sections": []})
        if path == "/api/overview":
            return self._json({"layout": []})
        if path == "/api/proxy":
            return self._json({"config": {"setting": "", "url": "",
                                          "source": "system", "direct": True}})
        return super().do_GET()

    def _json(self, obj):
        import json
        body = json.dumps(obj).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def dump(url: str) -> str:
    return subprocess.run(
        [CHROME, "--headless=new", "--disable-gpu", "--no-first-run",
         f"--user-data-dir={ROOT / 'build' / '.chrome-e2e'}",
         "--virtual-time-budget=6000", "--dump-dom", url],
        capture_output=True, text=True, timeout=120,
    ).stdout


def main() -> None:
    if not Path(CHROME).exists():
        print("boot_font_e2e: Chrome not installed, skipped")
        return

    with socketserver.TCPServer(("127.0.0.1", 0), H) as httpd:
        port = httpd.server_address[1]
        threading.Thread(target=httpd.serve_forever, daemon=True).start()
        base = f"http://127.0.0.1:{port}"
        plain = dump(f"{base}/popover.html")
        themed = dump(f"{base}/popover.html?theme=light")
        httpd.shutdown()

    failures = []
    for label, html, want_theme in (
        ("default", plain, None),
        ("?theme=light", themed, "light"),
    ):
        m = re.search(r"<html\b[^>]*>", html)
        tag = m.group(0) if m else ""
        if 'data-font="space-grotesk"' not in tag:
            failures.append(f"{label}: <html> is missing data-font=space-grotesk ({tag!r})")
        if want_theme and f'data-theme="{want_theme}"' not in tag:
            failures.append(f"{label}: <html> is missing data-theme={want_theme} ({tag!r})")

    css = (WEB / "app.css").read_text()
    if not re.search(r"--font-sans:\s*var\(--font-space-grotesk\)", css):
        failures.append("app.css: --font-sans fallback is not Space Grotesk")

    if failures:
        raise SystemExit("boot_font_e2e: FAIL\n  " + "\n  ".join(failures))
    print("boot_font_e2e: PASS — boot.js ran under CSP, theme + font applied")


if __name__ == "__main__":
    main()
