#!/usr/bin/env python3
"""Opt-in, credential-free QEMU/systemd integration fixture for network guards.

The base image is read-only. Each run preserves its overlay, serial log, SSH
metadata and results in a new private directory. No host services are modified.
"""

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import time
import uuid


def run(argv, **kwargs):
    return subprocess.run(argv, check=True, capture_output=True, text=True, **kwargs)


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def create_seed(path, public_key, instance):
    import pycdlib

    user_data = """#cloud-config
users:
  - name: runner
    uid: 1000
    groups: [sudo]
    shell: /bin/bash
    lock_passwd: true
    sudo: 'ALL=(ALL) NOPASSWD:ALL'
    ssh_authorized_keys:
      - %s
ssh_pwauth: false
disable_root: true
package_update: false
package_upgrade: false
write_files:
  - path: /etc/axis-network-fixture
    owner: root:root
    permissions: '0600'
    content: '%s'
runcmd:
  - [touch, /run/axis-fixture-ready]
""" % (public_key.strip(), instance)
    meta = "instance-id: %s\nlocal-hostname: axis-network-fixture\n" % instance
    iso = pycdlib.PyCdlib()
    iso.new(interchange_level=3, vol_ident="cidata", joliet=3, rock_ridge="1.09")
    for name, data, iso_name in [
        ("user-data", user_data.encode(), "/USERDATA.;1"),
        ("meta-data", meta.encode(), "/METADATA.;1"),
    ]:
        iso.add_fp(io.BytesIO(data), len(data), iso_name, rr_name=name, joliet_path="/" + name)
    iso.write(str(path))
    iso.close()


def ssh_args(work, port):
    return [
        "ssh", "-F", "/dev/null", "-i", str(work / "guest-key"),
        "-oIdentityAgent=none", "-oIdentitiesOnly=yes", "-oBatchMode=yes",
        "-oStrictHostKeyChecking=accept-new",
        "-oUserKnownHostsFile=" + str(work / "known_hosts"),
        "-oConnectTimeout=3", "-oConnectionAttempts=1",
        "-p", str(port), "runner@127.0.0.1",
    ]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", default=os.environ.get("AXIS_NETWORK_GUARD_IMAGE"))
    parser.add_argument("--image-sha256", default=os.environ.get("AXIS_NETWORK_GUARD_IMAGE_SHA256"))
    parser.add_argument("--axis", default=str(Path(__file__).resolve().parents[1] / "axis"))
    parser.add_argument("--work-dir", default=os.environ.get("AXIS_NETWORK_GUARD_WORK_DIR"))
    parser.add_argument("--boot-timeout", type=int, default=240)
    parser.add_argument("--test-timeout", type=int, default=900)
    parser.add_argument("--fault-injection", action="store_true")
    args = parser.parse_args()
    if os.environ.get("AXIS_NETWORK_GUARD_VM_TEST") != "1":
        parser.error("set AXIS_NETWORK_GUARD_VM_TEST=1 to explicitly provision the disposable fixture")
    if not args.image or not args.image_sha256 or not args.work_dir:
        parser.error("image, its independently verified SHA256, and a NEW work directory are required")
    if not 30 <= args.boot_timeout <= 600 or not 60 <= args.test_timeout <= 1800:
        parser.error("timeouts outside fixture bounds")
    image, binary = Path(args.image).resolve(strict=True), Path(args.axis).resolve(strict=True)
    if not image.is_file() or not binary.is_file():
        parser.error("image and binary must be regular files")
    if digest(image) != args.image_sha256.lower():
        parser.error("base image checksum mismatch")
    for name in ["qemu-system-x86_64", "qemu-img", "ssh", "scp", "ssh-keygen"]:
        if not shutil.which(name):
            parser.error("required fixture command missing: " + name)
    if not os.access("/dev/kvm", os.R_OK | os.W_OK):
        parser.error("KVM access required; do not silently fall back to CPU emulation")
    os.umask(0o077)
    work = Path(args.work_dir).absolute()
    work.mkdir(mode=0o700, parents=False, exist_ok=False)
    instance = "axis-net-fixture-" + uuid.uuid4().hex
    metadata = {"instance": instance, "image_sha256": args.image_sha256.lower(),
                "binary_sha256": digest(binary), "host_services_changed": False,
                "network": "restricted user networking; loopback-only guest SSH; no mounts or credentials"}
    (work / "fixture.json").write_text(json.dumps(metadata, indent=2))
    run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(work / "guest-key")])
    create_seed(work / "seed.iso", (work / "guest-key.pub").read_text(), instance)
    run(["qemu-img", "create", "-f", "qcow2", "-F", "qcow2", "-b", str(image), str(work / "overlay.qcow2"), "8G"])
    with socket.socket() as reserve:
        reserve.bind(("127.0.0.1", 0))
        port = reserve.getsockname()[1]
    # A live loopback-only listener is a positive control for the guest-to-host
    # denial test. Do not mistake an absent host service for network isolation.
    control = socket.socket()
    control.bind(("127.0.0.1", 0))
    control.listen(4)
    control_port = control.getsockname()[1]
    with socket.create_connection(("127.0.0.1", control_port), 2):
        pass
    with socket.create_connection(("8.8.8.8", 443), 5):
        pass
    command = [
        "qemu-system-x86_64", "-accel", "kvm", "-cpu", "host", "-machine", "q35",
        "-m", "2048", "-smp", "2", "-display", "none", "-nodefaults",
        "-device", "virtio-rng-pci", "-serial", "file:" + str(work / "console.log"),
        "-monitor", "none", "-no-reboot", "-boot", "order=c,strict=on",
        "-drive", "if=none,id=os,file=" + str(work / "overlay.qcow2") + ",format=qcow2",
        "-device", "virtio-blk-pci,drive=os,bootindex=1",
        "-drive", "if=none,id=seed,file=" + str(work / "seed.iso") + ",format=raw,readonly=on",
        "-device", "virtio-blk-pci,drive=seed",
        "-netdev", "user,id=net0,net=198.51.100.0/24,host=198.51.100.2,dhcpstart=198.51.100.15,restrict=on,ipv6=off,hostfwd=tcp:127.0.0.1:%d-:22" % port,
        "-device", "virtio-net-pci,netdev=net0,mac=52:54:00:12:34:56",
    ]
    (work / "qemu-command.json").write_text(json.dumps(command, indent=2))
    with (work / "qemu.log").open("w") as log:
        vm = subprocess.Popen(command, stdout=log, stderr=subprocess.STDOUT)
        (work / "qemu.pid").write_text(str(vm.pid))
        ssh = ssh_args(work, port)
        try:
            deadline = time.monotonic() + args.boot_timeout
            ready = False
            while time.monotonic() < deadline:
                if vm.poll() is not None:
                    raise RuntimeError("QEMU exited; see qemu.log and console.log")
                probe = subprocess.run(ssh + ["test -f /run/axis-fixture-ready && cat /proc/1/comm"], capture_output=True, text=True, timeout=8)
                if probe.returncode == 0 and probe.stdout.strip() == "systemd":
                    ready = True
                    break
                time.sleep(2)
            if not ready:
                raise RuntimeError("minimal guest boot/SSH not established; do not transfer candidate")
            # Verify the restricted guest cannot reach the host gateway or the Internet.
            isolation = "import socket,json; r=[]\nfor host,port in [('198.51.100.2',%d),('8.8.8.8',443)]:\n try:\n  s=socket.create_connection((host,port),2);s.close();r.append(True)\n except OSError:r.append(False)\nprint(json.dumps(r))" % control_port
            isolated = run(ssh + ["python3 -"], input=isolation, timeout=10)
            if json.loads(isolated.stdout) != [False, False]:
                raise RuntimeError("guest isolation checks failed; candidate transfer refused")
            print("Minimal systemd guest booted; host/Internet egress checks blocked.", flush=True)
            run(ssh + ["sudo mkdir -p /opt/axis-fixture && command -v nft && command -v ip && command -v unshare"], timeout=10)
            scp = ["scp", "-F", "/dev/null", "-i", str(work / "guest-key"),
                   "-oIdentityAgent=none", "-oIdentitiesOnly=yes", "-oBatchMode=yes",
                   "-oStrictHostKeyChecking=yes", "-oUserKnownHostsFile=" + str(work / "known_hosts"), "-P", str(port)]
            guest_runner = Path(__file__).with_name("network-guard-guest.py")
            run(scp + [str(binary), "runner@127.0.0.1:axis-candidate"], timeout=30)
            run(scp + [str(guest_runner), "runner@127.0.0.1:network-guard-guest.py"], timeout=30)
            installed = run(ssh + ["sudo install -o root -g root -m 0755 axis-candidate /usr/local/bin/axis && sudo install -o root -g root -m 0755 network-guard-guest.py /opt/axis-fixture/network-guard-guest.py && sha256sum /usr/local/bin/axis"], timeout=15)
            if installed.stdout.split()[0] != metadata["binary_sha256"]:
                raise RuntimeError("installed guest candidate hash mismatch")
            invocation = "sudo python3 /opt/axis-fixture/network-guard-guest.py --axis /usr/local/bin/axis --output /var/tmp/axis-network-results.json"
            if args.fault_injection:
                invocation += " --fault-injection"
            with (work / "guest-run.log").open("w") as guest_log:
                result = subprocess.run(ssh + [invocation], stdout=guest_log, stderr=subprocess.STDOUT,
                                        text=True, timeout=args.test_timeout)
            fetched = subprocess.run(ssh + ["sudo cat /var/tmp/axis-network-results.json"], capture_output=True, text=True, timeout=10)
            (work / "results.json").write_text(fetched.stdout)
            if result.returncode != 0 or fetched.returncode != 0:
                raise RuntimeError("guest integration trial failed; artifacts preserved")
            report = json.loads(fetched.stdout)
            if report.get("passed") is not True:
                raise RuntimeError("guest report did not pass; artifacts preserved")
            print(json.dumps({"passed": report["passed"], "cases": report["cases"]}, indent=2), flush=True)
            return 0
        finally:
            try:
                if ready:
                    subprocess.run(ssh + ["sudo journalctl --sync && sudo sync"], capture_output=True, timeout=10)
            finally:
                try:
                    vm.terminate()
                    try:
                        vm.wait(timeout=15)
                    except subprocess.TimeoutExpired:
                        vm.kill()
                        vm.wait(timeout=10)
                finally:
                    control.close()


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as error:
        print("network fixture failed: " + str(error), file=sys.stderr)
        sys.exit(1)
