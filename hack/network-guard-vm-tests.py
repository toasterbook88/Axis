#!/usr/bin/env python3
"""Hermetic checks for the disposable VM driver's host safety boundaries."""
import contextlib
import importlib.util
import io
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("network_guard_vm", Path(__file__).with_name("network-guard-vm.py"))
vm = importlib.util.module_from_spec(spec)
spec.loader.exec_module(vm)


class DriverTests(unittest.TestCase):
    def test_opt_in_required_before_any_process(self):
        with patch.dict(os.environ, {}, clear=True), patch("sys.argv", ["fixture"]), patch.object(vm.subprocess, "run") as run:
            with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                vm.main()
            run.assert_not_called()

    def test_wrong_image_digest_refuses_before_creating_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            image, binary = root / "image", root / "axis"
            image.write_bytes(b"image")
            binary.write_bytes(b"candidate")
            work = root / "trial"
            argv = ["fixture", "--image", str(image), "--axis", str(binary),
                    "--image-sha256", "0" * 64, "--work-dir", str(work)]
            with patch.dict(os.environ, {"AXIS_NETWORK_GUARD_VM_TEST": "1"}, clear=True), patch("sys.argv", argv), patch.object(vm.subprocess, "run") as run:
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    vm.main()
                run.assert_not_called()
            self.assertFalse(work.exists())

    def test_ssh_uses_only_fixture_key_and_known_hosts(self):
        args = vm.ssh_args(Path("/fixture"), 12345)
        self.assertEqual(args[args.index("-F") + 1], "/dev/null")
        self.assertEqual(args[args.index("-i") + 1], "/fixture/guest-key")
        self.assertIn("-oIdentityAgent=none", args)
        self.assertIn("-oIdentitiesOnly=yes", args)
        self.assertIn("-oUserKnownHostsFile=/fixture/known_hosts", args)
        self.assertEqual(args[-1], "runner@127.0.0.1")


if __name__ == "__main__":
    unittest.main()
