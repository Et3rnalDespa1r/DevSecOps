"""Record aggregate ZAP request coverage without storing session headers."""

import json
from collections import Counter
from pathlib import Path
from urllib.parse import urlsplit


def zap_pre_shutdown(zap):
    counts = Counter()
    for message in zap.core.messages(baseurl="http://127.0.0.1:8080"):
        request = message.get("requestHeader", "").splitlines()
        response = message.get("responseHeader", "").splitlines()
        if not request or not response:
            continue
        request_parts = request[0].split()
        response_parts = response[0].split()
        if len(request_parts) < 2 or len(response_parts) < 2:
            continue
        method, target = request_parts[:2]
        status = response_parts[1]
        path = urlsplit(target).path
        if path in ("/healthz", "/login", "/items", "/loans") or path.startswith(("/items/", "/loans/")):
            counts[(method, path, status)] += 1
    output = [
        {"method": method, "path": path, "status": status, "count": count}
        for (method, path, status), count in sorted(counts.items())
    ]
    Path("/zap/wrk/dast-coverage.json").write_text(json.dumps(output, indent=2) + "\n")
