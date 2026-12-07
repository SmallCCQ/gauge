#!/usr/bin/env python3
"""Click-through check: the Settings > About update action really calls the API.

Regression guard for v0.9.13: while settings are open the header update pill is
`display: none`, so the About row must carry its own action. Serves the real
web/ bundle with a mocked updater backend, clicks the row action, and prints
what happened (POSTs received, label before/after).

  python3 scripts/update_button_e2e.py
"""
from __future__ import annotations

import json
import socketserver
import subprocess
import threading
import http.server
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
WEB = ROOT / "web"
CHROME = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"

UPD = {"current": "0.9.10", "latest": "0.9.12", "available": True,
       "state": "available", "progress": 0, "can_apply": True,
       "release_url": "https://github.com/abcdlsj/gauge/releases/tag/v0.9.12"}
DOWN = dict(UPD, state="downloading", progress=37)
READY = dict(UPD, state="ready_to_restart", progress=100)

STATE = {"posts": [], "update": dict(UPD)}

SHIM = """<script>
(function () {
  var real = window.fetch.bind(window);
  window.__posts = [];
  window.fetch = function (input, init) {
    var method = ((init && init.method) || 'GET').toUpperCase();
    var url = typeof input === 'string' ? input : (input && input.url) || '';
    var path = (url.startsWith('http') ? new URL(url).pathname : url.split('?')[0]);
    if (method === 'GET') {
      if (path === '/api/update') return real(input, init);
      return real(input, init);
    }
    window.__posts.push(method + ' ' + path);
    return real(input, init);
  };
})();
</script>
<script>
window.addEventListener('load', function () {
  setTimeout(function () {
    var btn = document.querySelector('[data-apply-update]');
    var before = btn ? btn.textContent : null;
    if (btn) btn.click();
    setTimeout(function () {
      var after = document.querySelector('[data-apply-update], [data-about-card] .sx-btn');
      document.body.setAttribute('data-test', JSON.stringify({
        before: before,
        after: after ? after.textContent : null,
        help: (document.querySelector('[data-about-card] .sx-help') || {}).textContent || null,
        posts: window.__posts,
      }));
    }, 900);
  }, 1200);
});
</script>
"""


class H(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=str(WEB), **kw)

    def log_message(self, *_a):
        pass

    def _json(self, obj):
        body = json.dumps(obj).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):  # noqa: N802
        path = self.path.split("?")[0]
        if path == "/popover.html":
            html = (WEB / "popover.html").read_text().replace("<head>", "<head>\n" + SHIM, 1)
            b = html.encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("Content-Length", str(len(b)))
            self.end_headers()
            self.wfile.write(b)
            return
        if path == "/api/update":
            return self._json(STATE["update"])
        if path == "/api/settings":
            return self._json({"sections": []})
        if path == "/api/overview":
            return self._json({"layout": []})
        if path == "/api/proxy":
            return self._json({"config": {"setting": "", "url": "", "source": "system", "direct": True}})
        return super().do_GET()

    def do_POST(self):  # noqa: N802
        path = self.path.split("?")[0]
        length = int(self.headers.get("Content-Length") or 0)
        self.rfile.read(length)
        if path == "/api/update/apply":
            STATE["update"] = dict(DOWN)
            return self._json(STATE["update"])
        if path == "/api/update/check":
            return self._json(STATE["update"])
        if path == "/api/update/commit":
            return self._json({"ok": True})
        return self._json({"error": "nope"})


def main() -> None:
    with socketserver.TCPServer(("127.0.0.1", 0), H) as httpd:
        port = httpd.server_address[1]
        threading.Thread(target=httpd.serve_forever, daemon=True).start()
        url = f"http://127.0.0.1:{port}/popover.html?settings=general&theme=light"
        out = subprocess.run(
            [CHROME, "--headless=new", "--disable-gpu", "--no-first-run",
             f"--user-data-dir={ROOT / 'build' / '.chrome-e2e'}",
             "--virtual-time-budget=8000", "--dump-dom", url],
            capture_output=True, text=True, timeout=120,
        ).stdout
        httpd.shutdown()
    import re
    m = re.search(r'data-test="([^"]+)"', out)
    if not m:
        raise SystemExit("harness: no data-test attribute — click never ran\n" + out[-2000:])
    data = json.loads(m.group(1).replace("&quot;", '"'))
    print(json.dumps(data, indent=2, ensure_ascii=False))

    failures = []
    if (data.get("before") or "").strip() != "Update":
        failures.append(f"About action rendered {data.get('before')!r}, want 'Update'")
    if "0.9.12" not in (data.get("help") or ""):
        failures.append(f"About row does not name the release (help={data.get('help')!r})")
    if "POST /api/update/apply" not in (data.get("posts") or ["POST"]):
        failures.append(f"click did not reach /api/update/apply (posts={data.get('posts')})")
    if "Downloading" not in (data.get("after") or ""):
        failures.append(f"row did not switch to progress (after={data.get('after')!r})")
    if failures:
        raise SystemExit("update_button_e2e: FAIL\n  " + "\n  ".join(failures))
    print("update_button_e2e: PASS")


if __name__ == "__main__":
    main()
