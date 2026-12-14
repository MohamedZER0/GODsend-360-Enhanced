"""Exercise the synthetic Compose deployment over verified HTTPS."""
import json
import os
import ssl
import sys
import time
import urllib.request as http

origin = os.environ["NAS_ORIGIN"]
tls = ssl.create_default_context(cafile=os.environ["NAS_TLS"] + "/ca.crt")
browser = http.build_opener(http.ProxyHandler({}), http.HTTPSHandler(context=tls),
                            http.HTTPCookieProcessor())
headers = {"Origin": origin, "Content-Type": "application/json"}


def request(route, body=None):
    data = None if body is None else json.dumps(body).encode()
    req = http.Request(origin + "/api/v1/" + route, data, headers)
    with browser.open(req, timeout=15) as response:
        return json.load(response)


phase = sys.argv[1]
session = request("auth/login", {"username": "fixture", "password": os.environ["FIXTURE_PASSWORD"]})
headers["X-CSRF-Token"] = session["csrf"]
if phase == "scan":
    job = request("scans", {"full": False})
    for _ in range(100):
        job = request(f"scans/{job['id']}")
        if job["status"] != "running":
            break
        time.sleep(0.1)
    assert job["status"] == "completed", job
dashboard = request("dashboard")
assert dashboard["stats"]["packages"] == 1, dashboard["stats"]
if phase == "replacement":
    assert dashboard["availability"] == "changed"
    assert request("scans")["items"][0]["status"] == "interrupted"
else:
    assert dashboard["availability"] == "available"
print("Verified", phase)
