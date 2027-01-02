"""Safety and measurement contracts for the desktop benchmark."""

import io
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("bench-desktop.py")
bench = runpy.run_path(str(SCRIPT))


class DesktopFixture(unittest.TestCase):
    def test_only_first_known_event_is_measured(self):
        events = {}
        bench["read_timings"](io.BytesIO(
            b"opaque output\n"
            b"lune-startup unknown 1200\n"
            b"lune-startup composer_ready 2100\n"
            b"lune-startup composer_ready 3400\n"
            b"lune-startup input_frame 4300\n"
            b"lune-startup main invalid\n"
        ), 1000, events)
        self.assertEqual(events, {"composer_ready": 1.1, "input_frame": 3.3})

    @unittest.skipUnless(os.name == "nt", "Windows desktops")
    def test_mismatched_desktop_never_launches(self):
        with tempfile.TemporaryDirectory() as tmp:
            output = Path(tmp) / "report.json"
            env = dict(os.environ, LUNE_TEST_DESKTOP="LuneTrial-invalid", LUNE_TEST_OUTPUT=str(output))
            p = subprocess.run([sys.executable, "-B", SCRIPT, tmp], capture_output=True, env=env, timeout=12)
            self.assertNotEqual(p.returncode, 0)
            self.assertIn(b"refusing to run outside the temporary desktop", p.stderr)
            self.assertFalse(output.exists())


if __name__ == "__main__":
    unittest.main()
