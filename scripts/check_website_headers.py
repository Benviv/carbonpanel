#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Check the public website's live response policy after an edge change."""

import json
from pathlib import Path
import re
from urllib.request import Request, urlopen


SITE = "https://carbonpanel.dev"
POLICY = Path(__file__).resolve().parents[1] / "packaging/website/cloudflare-response-rules.json"


def check_headers(headers, expected):
    errors = []
    for name, operation in expected.items():
        values = headers.get_all(name, [])
        wanted = operation["value"]
        if name == "strict-transport-security" and len(values) == 1:
            match = re.match(r"max-age=(\d+)(?:\s*;|$)", values[0], re.IGNORECASE)
            minimum = re.fullmatch(r"max-age=(\d+)", wanted)
            if match and minimum and int(match[1]) >= int(minimum[1]):
                continue
        if values != [wanted]:
            errors.append(f"expected a single {name} header matching the site policy")
    if headers.get_all("Set-Cookie"):
        errors.append("public HTML sets a cookie")
    if any(value.strip().lower() == "true"
           for value in headers.get_all("Access-Control-Allow-Credentials", [])):
        errors.append("public HTML permits credentialed CORS")
    return errors


def main():
    baseline, homepage = (
        rule["action_parameters"]["headers"]
        for rule in json.loads(POLICY.read_text(encoding="utf-8"))["rules"]
    )
    passed = True
    for path, expected in (
        ("/", {**baseline, **homepage}),
        ("/docs/", baseline),
        ("/docs/nightly/", baseline),
    ):
        try:
            request = Request(SITE + path, headers={
                "Origin": "https://example.org",
                "User-Agent": "CarbonPanel-Public-Website-Header-Check/1.0",
            })
            with urlopen(request, timeout=15) as response:
                if response.geturl().rstrip("/") != (SITE + path).rstrip("/"):
                    errors = ["unexpected redirect"]
                elif response.status != 200 or response.headers.get_content_type() != "text/html":
                    errors = ["expected a successful HTML response"]
                else:
                    errors = check_headers(response.headers, expected)
        except OSError:
            errors = ["could not fetch HTTPS response"]
        print(f"{path}: " + ("; ".join(errors) if errors else "pass"))
        passed &= not errors
    return 0 if passed else 1


if __name__ == "__main__":
    raise SystemExit(main())
