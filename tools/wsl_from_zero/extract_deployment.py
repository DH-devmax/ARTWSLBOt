#!/usr/bin/env python3
"""Extract and decrypt the Wangshangliao deployment from ARTWSLBOt.

ARTWSLBOt stores the deployment only in PostgreSQL:
    table  native_deployment (singleton=true)
    column sealed   bytea
    encryption      AES-256-GCM, nonce(12) || ciphertext+tag, AAD = "native-deployment:v1"
    key             MASTER_KEY from ARTWSLBOt .env (base64 of 32 bytes)

Usage:
    python extract_artwsl_deployment.py --project /path/to/ARTWSLBOt
    python extract_artwsl_deployment.py --project . --out deployment.json
    python extract_artwsl_deployment.py --sealed-b64 "$(docker compose exec -T postgres \
        psql -U wsl_owner -d wsl -Atc \"SELECT encode(sealed,'base64') FROM native_deployment WHERE singleton\")"

The script never prints secrets unless --print-secrets is given. The output JSON
is written with mode 0600 and can be consumed by the Wangshangliao runner.
"""

from __future__ import annotations

import argparse
import base64
import json
import os
import subprocess
import sys
from pathlib import Path

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

SCOPE = b"native-deployment:v1"
SUMMARY_FIELDS = (
    "origin",
    "protocol_version",
    "desktop_platform",
    "device_id",
    "captcha_id",
    "app_key",
)


def parse_env_file(path: Path) -> dict[str, str]:
    values: dict[str, str] = {}
    if not path.is_file():
        return values
    for raw in path.read_text(encoding="utf-8").splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
            value = value[1:-1]
        values[key.strip()] = value
    return values


def read_sealed_from_postgres(project: Path, compose_file: str | None) -> bytes:
    command = ["docker", "compose"]
    if compose_file:
        command += ["-f", compose_file]
    command += [
        "exec", "-T", "postgres", "psql", "-U", "wsl_owner", "-d", "wsl", "-Atc",
        "SELECT encode(sealed,'base64') FROM native_deployment WHERE singleton",
    ]
    try:
        result = subprocess.run(command, cwd=project, capture_output=True, text=True, timeout=60)
    except (OSError, subprocess.SubprocessError) as exc:
        raise SystemExit(f"failed to run docker compose: {exc}") from None
    if result.returncode != 0:
        raise SystemExit(
            "docker compose psql failed. Is the stack running in this project directory?\n"
            + result.stderr.strip()[:1000]
        )
    text = "".join(result.stdout.split())
    if not text:
        raise SystemExit("native_deployment table is empty (no configuration imported)")
    try:
        return base64.b64decode(text, validate=True)
    except Exception:
        raise SystemExit("psql did not return valid base64") from None


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--project", type=Path, default=Path("."), help="ARTWSLBOt project directory containing .env / compose.yaml")
    parser.add_argument("--env-file", type=Path, help="explicit .env path (default: <project>/.env)")
    parser.add_argument("--master-key", help="base64 MASTER_KEY (default: from env / .env)")
    parser.add_argument("--sealed-b64", help="base64 of native_deployment.sealed (skips docker/psql)")
    parser.add_argument("--sealed-file", type=Path, help="file containing base64 or raw sealed bytes")
    parser.add_argument("--compose-file", help="explicit compose file name for docker compose")
    parser.add_argument("--out", type=Path, default=Path("deployment.json"))
    parser.add_argument("--print-secrets", action="store_true", help="print full decrypted deployment to stdout")
    args = parser.parse_args()

    project = args.project.resolve()
    env_file = args.env_file or (project / ".env")
    env_values = parse_env_file(env_file)

    master_key_text = args.master_key or os.environ.get("MASTER_KEY") or env_values.get("MASTER_KEY", "")
    master_key_text = master_key_text.strip()
    if not master_key_text:
        raise SystemExit(f"MASTER_KEY not found in environment or {env_file}")
    try:
        master_key = base64.b64decode(master_key_text, validate=True)
    except Exception:
        raise SystemExit("MASTER_KEY is not valid base64") from None
    if len(master_key) != 32:
        raise SystemExit(f"MASTER_KEY must decode to 32 bytes, got {len(master_key)}")

    if args.sealed_b64:
        try:
            sealed = base64.b64decode("".join(args.sealed_b64.split()), validate=True)
        except Exception:
            raise SystemExit("--sealed-b64 is not valid base64") from None
    elif args.sealed_file:
        raw = args.sealed_file.read_bytes()
        try:
            sealed = base64.b64decode(b"".join(raw.split()), validate=True)
        except Exception:
            sealed = raw
    else:
        sealed = read_sealed_from_postgres(project, args.compose_file)

    if len(sealed) < 12 + 16:
        raise SystemExit(f"sealed value is too short ({len(sealed)} bytes)")
    try:
        plain = AESGCM(master_key).decrypt(sealed[:12], sealed[12:], SCOPE)
    except Exception:
        raise SystemExit("AES-GCM decrypt failed: wrong MASTER_KEY or not a native-deployment:v1 vault value") from None
    try:
        deployment = json.loads(plain)
    except Exception:
        raise SystemExit("decrypted deployment is not valid JSON") from None
    if not isinstance(deployment, dict):
        raise SystemExit("decrypted deployment is not a JSON object")

    summary = {name: deployment.get(name) for name in SUMMARY_FIELDS}
    summary["headers"] = sorted((deployment.get("headers") or {}).keys())
    summary["metadata_length"] = len(deployment.get("metadata") or [])
    summary["keys_present"] = {
        name: bool(deployment.get(name))
        for name in ("signing_seed", "body_key", "message_key", "server_key")
    }
    print(json.dumps(summary, ensure_ascii=False, indent=2))
    if args.print_secrets:
        print(json.dumps(deployment, ensure_ascii=False, indent=2))

    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(deployment, ensure_ascii=False, indent=2) + "\n", encoding="utf-8", newline="\n")
    if os.name != "nt":
        os.chmod(args.out, 0o600)
    print(f"\nwrote {args.out.resolve()} (mode 0600 on POSIX)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
