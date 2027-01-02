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
    def test_view_build_and_input_are_separate(self):
        events = dict(view_start=100, view_built=112, first_frame=125,
                      input_changed=155, input_frame=163)
        self.assertEqual(bench["render_durations"](events, 150), {
            "view_build_ms": 12, "first_frame_after_build_ms": 13,
            "post_to_change_ms": 5, "change_to_frame_ms": 8,
        })
        with self.assertRaises(RuntimeError):
            bench["render_durations"](events, 156)
        del events["input_changed"]
        with self.assertRaises(RuntimeError):
            bench["render_durations"](events, 150)

    def test_concurrent_startup_stages_are_not_added_together(self):
        events = dict(private_start=10, private_store=80, host_start=20, local_host=110,
                      storage_wait=100, storage_ready=110, prepared=112,
                      window_start=60, window_created=100, workspace=130, composer_ready=152)
        self.assertEqual(bench["stage_durations"](events), {
            "private_open_ms": 70, "host_open_ms": 90, "storage_block_ms": 10,
            "prepare_ms": 2, "native_create_ms": 40, "workspace_to_input_ms": 22,
        })
        with self.assertRaises(RuntimeError):
            bench["stage_durations"](dict(events, storage_ready=99))
        del events["host_start"]
        with self.assertRaises(RuntimeError):
            bench["stage_durations"](events)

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
