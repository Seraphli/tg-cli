"""Forward the test Bot API and Gemini traffic, recording Telegram acknowledgements."""

import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import threading
import time
from urllib.error import HTTPError
from urllib.parse import parse_qsl, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


artifacts = Path(os.environ["AGY_EVIDENCE"])
upstream = os.environ["E2E_AGY_GEMINI_BASE_URL"].rstrip("/")
token = json.loads(Path(os.environ["CREDENTIALS"]).read_text())["botToken"]
lock = threading.Lock()
opener = build_opener(NoRedirect())


class Relay(BaseHTTPRequestHandler):
    def log_message(self, format, *args):
        pass

    def do_GET(self):
        self.forward()

    def do_POST(self):
        self.forward()

    def forward(self):
        request_path = urlsplit(self.path).path
        telegram = request_path.startswith((f"/bot{token}/", f"/file/bot{token}/"))
        if not telegram and not request_path.startswith(("/v1beta/", "/v1/")):
            self.send_error(404)
            return
        data = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        headers = {key: self.headers[key] for key in ("Content-Type", "Authorization", "x-goog-api-key") if key in self.headers}
        method = request_path.rsplit("/", 1)[-1]
        tls_base = "https://api.telegram.org" if telegram else upstream
        if not telegram and self.command == "POST" and (artifacts / "fail-model").exists():
            response = json.dumps({"error": {"code": 400, "status": "INVALID_ARGUMENT", "message": "AGY_E2E_MODEL_FAILURE"}}).encode()
            self.send_response(400)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(response)
            return
        try:
            request = Request(tls_base + self.path, data=data if self.command == "POST" else None,
                              headers=headers, method=self.command)
            record_api = telegram and method != "getUpdates" and not request_path.startswith("/file/")
            for attempt in range(2):
                try:
                    received = opener.open(request, timeout=45)
                except HTTPError as exc:
                    received = exc
                with received:
                    response = received.read() if record_api else None
                    if response is not None:
                        self.record(method, received.status, data, response)
                        if received.status == 429 and attempt == 0:
                            delay = json.loads(response).get("parameters", {}).get("retry_after", 0)
                            if 0 < delay <= 30:
                                time.sleep(delay + 0.2)
                                continue
                    self.send_response(received.status)
                    self.send_header("Content-Type", received.headers.get("Content-Type", "application/octet-stream"))
                    self.end_headers()
                    if response is not None:
                        self.wfile.write(response)
                    else:
                        if not telegram and self.command == "POST":
                            deadline = time.monotonic() + 45
                            while (artifacts / "hold-model").exists() and time.monotonic() < deadline:
                                time.sleep(0.2)
                        for chunk in iter(lambda: received.read1(8192), b""):
                            self.wfile.write(chunk)
                    return
        except (BrokenPipeError, ConnectionResetError):
            pass
        except Exception as exc:
            print(f"relay: {'telegram' if telegram else 'gemini'} {type(exc).__name__}", flush=True)

    def record(self, method, status, data, response):
        try:
            result = json.loads(response)
        except ValueError:
            return
        try:
            request = json.loads(data)
        except ValueError:
            request = dict(parse_qsl(data.decode(errors="replace"))) if b"Content-Disposition:" not in data else {}
        record = json.dumps({"method": method, "http": status, "request": request, **result}, ensure_ascii=False)
        record = record.replace(token, "[redacted]")
        with lock, (artifacts / "telegram.jsonl").open("a") as log:
            log.write(record + "\n")


with ThreadingHTTPServer(("127.0.0.1", 0), Relay) as server:
    print(f"http://127.0.0.1:{server.server_port}", flush=True)
    server.serve_forever()
