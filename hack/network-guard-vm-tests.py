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
guest_spec = importlib.util.spec_from_file_location("network_guard_guest", Path(__file__).with_name("network-guard-guest.py"))
guest = importlib.util.module_from_spec(guest_spec)
guest_spec.loader.exec_module(guest)


class DriverTests(unittest.TestCase):
    def test_cleanup_handles_veth_disappearing_after_namespace_removal(self):
        with tempfile.TemporaryDirectory() as tmp:
            trial = guest.Trial.__new__(guest.Trial)
            trial.root = Path(tmp)
            trial.injection_mounts, trial.plans, trial.units, trial.namespaces = [], [], [], []
            trial.links = ["fixture-link"]
            trial.config_installed = False
            trial.report = {"passed": True}
            inventory_body = '[]'
            def command(argv, **kwargs):
                if argv == ["ip", "link", "show", "fixture-link"]:
                    return {"returncode": 0, "stdout": "exists", "stderr": ""}
                if argv == ["ip", "link", "delete", "fixture-link"]:
                    return {"returncode": 1, "stdout": "", "stderr": "Cannot find device"}
                if argv == ["ip", "-j", "link", "show"]:
                    return {"returncode": 0, "stdout": inventory_body, "stderr": ""}
                self.fail("unexpected command " + repr(argv))
            trial.cmd = command
            trial.cleanup()
            self.assertTrue(trial.report["passed"])
            self.assertEqual(trial.report["cleanup_errors"], [])
            inventory_body = '[{"ifname":"fixture-link"}]'
            trial.cleanup()
            self.assertFalse(trial.report["passed"])
            self.assertIn('link cleanup failed: fixture-link', trial.report["cleanup_errors"])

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

    def test_expired_waits_for_delayed_journal_completion(self):
        import json as _json
        trial = guest.Trial.__new__(guest.Trial)
        plan = {"id": "plan-journal-wait"}
        unit = "axis-network-guard-plan-journal-wait-rollback.service"
        trial.timings = {plan["id"]: {"not_before": 100.0, "timer_kind": "rollback"}}
        trial.wait = lambda fn, timeout, label: None
        trial.table_present = lambda p, record=False: (False, None)
        trial.snapshot = lambda p: {"table_present": False}
        trial.reachability = lambda blocked: {"passed": True}
        checks = []
        trial.check = lambda case, name, ok, detail: checks.append((name, ok, detail))
        calls = {"count": 0}
        def fake_cmd(argv, **kwargs):
            calls["count"] += 1
            if calls["count"] == 1:
                return {"returncode": 0, "stdout": "", "stderr": ""}
            entry = {
                "_SYSTEMD_UNIT": unit,
                "__REALTIME_TIMESTAMP": str(int(105.0 * 1000000)),
                "MESSAGE": _json.dumps({"id": plan["id"], "state": "rolled-back", "table_present": False}),
            }
            return {"returncode": 0, "stdout": _json.dumps(entry) + "\n", "stderr": ""}
        trial.cmd = fake_cmd
        with patch.object(guest.time, "time", return_value=105.0), patch.object(guest.time, "sleep", lambda _: None):
            trial.expired({"checks": []}, plan)
        self.assertEqual(calls["count"], 2)
        journal_check = next(c for c in checks if c[0] == "real independent timer service reports completed rollback")
        self.assertTrue(journal_check[1])


if __name__ == "__main__":
    unittest.main()
