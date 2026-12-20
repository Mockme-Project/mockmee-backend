"""Validate Mockmee's live provider configuration without creating an invoice."""

import argparse
import base64
from datetime import datetime, timedelta, timezone
import ipaddress
import json
import os
from pathlib import Path
import sys
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def read_config(path):
    config = {}
    if path.exists():
        for line in path.read_text().splitlines():
            if line.strip().startswith("#") or "=" not in line:
                continue
            name, value = line.split("=", 1)
            value = value.strip()
            if len(value) > 1 and value[0] in "\"'" and value[0] == value[-1]:
                value = value[1:-1]
            config[name.strip()] = value
    return config | dict(os.environ)


def fetch_json(request, service):
    try:
        with build_opener(NoRedirect()).open(request, timeout=12) as response:
            return json.loads(response.read(1 << 20))
    except HTTPError as error:
        raise RuntimeError(f"{service} returned HTTP {error.code}") from None
    except (URLError, TimeoutError):
        raise RuntimeError(f"{service} is unreachable from this machine") from None
    except (ValueError, TypeError):
        raise RuntimeError(f"{service} returned an invalid JSON response") from None


def check_coingecko(config, keyless):
    key = config.get("COINGECKO_DEMO_API_KEY", "")
    if not key and not keyless:
        raise RuntimeError("COINGECKO_DEMO_API_KEY is empty. Add the Demo key to .env.")
    day = datetime.now(timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0)
    start, end = day - timedelta(days=2), day - timedelta(days=1)
    query = urlencode({
        "vs_currency": "usd", "interval": "hourly",
        "from": int(start.timestamp()), "to": int(end.timestamp()),
    })
    headers = {"x-cg-demo-api-key": key} if key and not keyless else {}
    request = Request("https://api.coingecko.com/api/v3/coins/zcash/market_chart/range?" + query, headers=headers)
    result = fetch_json(request, "CoinGecko")
    prices = result.get("prices", []) if isinstance(result, dict) else []
    if len(prices) < 2:
        raise RuntimeError("CoinGecko returned fewer than two price samples")
    label = "Demo key" if headers else "keyless"
    print(f"CoinGecko ZEC/USD ({label}): {len(prices)} hourly samples, HTTP 200")
    print(f"  Example call window: {start.isoformat()} to {end.isoformat()}")


def check_zallet(config):
    names = ("ZALLET_RPC_URL", "ZALLET_RPC_USER", "ZALLET_RPC_PASSWORD", "ZALLET_ACCOUNT_UUID")
    missing = [name for name in names if not config.get(name)]
    if missing:
        raise RuntimeError("Set the private Zallet connection variables: " + ", ".join(missing))
    endpoint, user, password, account = (config[name] for name in names)
    url = urlsplit(endpoint)
    try:
        loopback = ipaddress.ip_address(url.hostname).is_loopback
    except ValueError:
        loopback = url.hostname == "localhost"
    if (not url.hostname or url.username is not None or url.query or url.fragment
            or (url.scheme != "https" and (url.scheme != "http" or not loopback))):
        raise RuntimeError("Use Zallet over loopback HTTP or private HTTPS with separate credentials")

    def rpc(method, params):
        auth = base64.b64encode(f"{user}:{password}".encode()).decode()
        data = json.dumps({"jsonrpc": "2.0", "method": method, "params": params, "id": "preflight"}).encode()
        req = Request(endpoint, data, {"Content-Type": "application/json", "Authorization": f"Basic {auth}"})
        packet = fetch_json(req, "Zallet")
        if not isinstance(packet, dict) or packet.get("id") != "preflight" or packet.get("error") or "result" not in packet:
            raise RuntimeError(f"Zallet did not complete {method}")
        return packet["result"]

    status = rpc("getwalletstatus", [])
    details = rpc("z_getaccount", [account])
    if not isinstance(status, dict) or not isinstance(details, dict):
        raise RuntimeError("Zallet returned an unexpected wallet or account state")
    node = (status.get("node_tip") or {}).get("height")
    wallet = (status.get("wallet_tip") or {}).get("height")
    scanned = status.get("fully_synced_height")
    print(f"Zallet private account reachable. Node={node}, wallet={wallet}, scanned={scanned}")
    heights = (node, wallet, scanned)
    if status.get("locked") or not all(isinstance(height, int) and height > 0 for height in heights) or min(wallet, scanned) < node - 1:
        raise RuntimeError("Wait for Zallet to scan to the Zebra node tip before paying")
    print("Zallet sync preflight passed. Mockmee will check the testnet address when the backend starts.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--env", type=Path, default=Path(__file__).resolve().parents[1] / ".env")
    parser.add_argument("--coingecko-only", action="store_true")
    parser.add_argument("--keyless", action="store_true", help="check public prices without using the Demo key")
    args = parser.parse_args()
    config = read_config(args.env)
    checks = [(check_coingecko, (config, args.keyless))]
    if not args.coingecko_only:
        checks.append((check_zallet, (config,)))
    failed = False
    for check, inputs in checks:
        try:
            check(*inputs)
        except (OSError, ValueError, RuntimeError) as error:
            print(f"Preflight: {error}", file=sys.stderr)
            failed = True
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
