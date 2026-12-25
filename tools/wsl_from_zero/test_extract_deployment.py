import base64
import io
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from tools.wsl_from_zero import extract_deployment as tool


class DeploymentBackupTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.out = self.root / "deployment.sealed.json"
        self.summary = {"revision": 7, "sealed_bytes": 64}
        self.backup = dict(self.summary, sealed_b64=base64.b64encode(bytes(range(64))).decode())
        self.run = self.enter_patch("subprocess.run")
        self.stdout = self.enter_patch("sys.stdout", new_callable=io.StringIO)
        self.stderr = self.enter_patch("sys.stderr", new_callable=io.StringIO)

    def enter_patch(self, name, **options):
        mock = patch(name, **options)
        self.addCleanup(mock.stop)
        return mock.start()

    def test_default_only_queries_metadata(self):
        self.run.return_value.stdout = json.dumps(self.summary).encode()
        with patch.object(tool, "write_backup") as write:
            tool.main(["--project", str(self.root)])
        write.assert_not_called()
        command = self.run.call_args.args[0]
        self.assertIn("PGOPTIONS=-c default_transaction_read_only=on", command)
        self.assertIn("octet_length(sealed)", command[-1])
        self.assertNotIn("encode(", command[-1])
        self.assertNotIn("accounts", command[-1])
        self.assertEqual(json.loads(self.stdout.getvalue()), self.summary)

    @unittest.skipUnless(os.name == "posix", "private backup creation requires POSIX")
    def test_private_backup_and_offline_check(self):
        self.run.return_value.stdout = json.dumps(self.backup).encode()
        tool.main(["--out", str(self.out)])
        self.assertEqual(stat.S_IMODE(self.out.stat().st_mode), 0o600)
        self.assertEqual(json.loads(self.out.read_text()), self.backup)
        tool.main(["--sealed-file", str(self.out)])
        self.run.assert_called_once()
        self.assertEqual([json.loads(row) for row in self.stdout.getvalue().splitlines()],
                         [self.summary, self.summary])

    @unittest.skipUnless(os.name == "posix", "private backup creation requires POSIX")
    def test_no_overwrite_or_link_following(self):
        self.run.return_value.stdout = json.dumps(self.backup).encode()
        self.out.write_text("unchanged")
        link = self.root / "link.sealed.json"
        link.symlink_to(self.out)
        for path in (self.out, link):
            with self.assertRaisesRegex(SystemExit, "already exists"):
                tool.main(["--out", str(path)])
        self.assertEqual(self.out.read_text(), "unchanged")

    def test_reject_malformed_or_extra_fields(self):
        for record in (self.summary, dict(self.backup, revision=True),
                       dict(self.backup, sealed_bytes=63), dict(self.backup, sealed_b64="!!!"),
                       dict(self.backup, unexpected="synthetic-private-value")):
            self.out.write_text(json.dumps(record))
            with self.assertRaisesRegex(SystemExit, "Malformed"):
                tool.main(["--sealed-file", str(self.out)])
        self.run.assert_not_called()
        self.assertEqual(self.stdout.getvalue(), "")

    def test_no_secrets_in_command_errors(self):
        private = "synthetic-private-value"
        for args in (["--master-key", private], ["--print-secrets"], ["--out", "deployment.json"]):
            with self.assertRaises(SystemExit):
                tool.main(args)
        self.run.assert_not_called()
        self.run.side_effect = subprocess.CalledProcessError(1, "psql", stderr=private)
        with self.assertRaises(SystemExit) as error:
            tool.main([])
        self.assertNotIn(private, str(error.exception) + self.stderr.getvalue() + self.stdout.getvalue())
