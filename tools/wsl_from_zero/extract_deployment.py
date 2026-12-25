"""Inspect a deployment revision or back up its sealed envelope without opening it."""

import argparse
import base64
import json
import os
from pathlib import Path
import subprocess


class Parser(argparse.ArgumentParser):
    def error(self, message):
        # Obsolete options may include secrets. Do not repeat their values.
        self.exit(2, "Invalid arguments; use --help for supported options.\n")


def read_deployment(project, compose_file, backup):
    command = ["docker", "compose"]
    if compose_file:
        command += ["-f", compose_file]
    fields = "'revision', version, 'sealed_bytes', octet_length(sealed)"
    if backup:
        fields += ", 'sealed_b64', replace(encode(sealed, 'base64'), E'\\n', '')"
    command += [
        "exec", "-T", "-e", "PGOPTIONS=-c default_transaction_read_only=on",
        "postgres", "psql", "-X", "-qAtw", "-v", "ON_ERROR_STOP=1",
        "-U", "wsl_owner", "-d", "wsl", "-c",
        f"SELECT json_build_object({fields}) FROM native_deployment WHERE singleton",
    ]
    try:
        result = subprocess.run(command, cwd=project, capture_output=True, check=True, timeout=60)
    except (OSError, subprocess.SubprocessError):
        raise SystemExit("Cannot read deployment; check the Compose project and PostgreSQL.") from None
    if not result.stdout.strip():
        raise SystemExit("No deployment has been imported.")
    return result.stdout


def validate(raw, backup):
    try:
        record = json.loads(raw)
        fields = {"revision", "sealed_bytes"}
        if backup:
            fields.add("sealed_b64")
        if not isinstance(record, dict) or set(record) != fields:
            raise ValueError
        revision, size = record["revision"], record["sealed_bytes"]
        if type(revision) is not int or revision < 1 or type(size) is not int or size <= 12 + 16:
            raise ValueError
        if backup and len(base64.b64decode(record["sealed_b64"], validate=True)) != size:
            raise ValueError
    except (ValueError, TypeError, RecursionError):
        raise SystemExit("Malformed deployment record or truncated envelope.") from None
    return record


def write_backup(path, record):
    # Create with private permissions from the start; never follow an existing link.
    try:
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    except FileExistsError:
        raise SystemExit("Destination already exists; choose a new file.") from None
    except OSError:
        raise SystemExit("Cannot create private backup; check the destination directory.") from None
    try:
        with os.fdopen(fd, "w", encoding="ascii") as stream:
            json.dump(record, stream)
            stream.write("\n")
    except OSError:
        raise SystemExit("Backup write failed; discard the incomplete file.") from None


def main(argv=None):
    parser = Parser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--project", type=Path, default=Path("."), help="trusted Compose project root")
    parser.add_argument("--compose-file", help="Compose file relative to the project root")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--out", type=Path, help="new POSIX backup file ending in .sealed.json")
    mode.add_argument("--sealed-file", type=Path, help="check an existing backup offline (structure only)")
    args = parser.parse_args(argv)
    if args.out and (os.name != "posix" or not args.out.name.endswith(".sealed.json")):
        parser.error("invalid backup destination")
    if args.sealed_file:
        try:
            raw = args.sealed_file.read_bytes()
        except OSError:
            raise SystemExit("Cannot read the backup file.") from None
    else:
        raw = read_deployment(args.project, args.compose_file, bool(args.out))
    record = validate(raw, bool(args.out or args.sealed_file))
    if args.out:
        write_backup(args.out, record)
    print(json.dumps({key: record[key] for key in ("revision", "sealed_bytes")}))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
