"""Exercise the repository ignore rules without creating a database."""

import os
import subprocess
import unittest
from pathlib import Path


class SQLiteIgnoreTest(unittest.TestCase):
    def test_databases_and_sidecars_only(self):
        ignored = [
            f"{folder}fixture.{extension}{suffix}"
            for folder in ("", "data/nested/")
            for extension in ("db", "sqlite", "sqlite3")
            for suffix in ("", "-wal", "-shm")
        ]
        visible = ["schema.sql", "fixture.db.go", "data/nested/fixture.sqlite3.sql"]
        result = subprocess.run(
            ["git", "-c", f"core.excludesFile={os.devnull}", "check-ignore", "--no-index", "--stdin"],
            cwd=Path(__file__).resolve().parents[1],
            input="\n".join(ignored + visible) + "\n",
            text=True, capture_output=True, check=True,
        )
        self.assertCountEqual(result.stdout.splitlines(), ignored)
