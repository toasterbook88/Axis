#!/usr/bin/env python3
"""Opt-in destructive fixture trial. Run ONLY in an explicitly marked disposable VM.

Prerequisites: root, systemd as PID 1, nftables, iproute2, util-linux, OpenSSH,
Python 3, UID 1000 with passwordless sudo, and a trusted installed AXIS binary.
The caller provisions /etc/axis-network-fixture as a root-owned nonempty file.
No host credentials or external network are required. Results retain actual command
outputs and kernel/unit observations; receipts on disk are never acceptance proof.
"""
import argparse
import concurrent.futures
import ctypes
import datetime
import hashlib
import http.server
import json
import os
from pathlib import Path
import pwd
import signal
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import time
import traceback

MARKER = Path('/etc/axis-network-fixture')
TARGETS = ['192.0.2.1', '2001:db8:1::1']
BRIDGE = 'axis-fixture0'
PORT = 9099
PEER_PROBE = '''import concurrent.futures,json,socket
T=['192.0.2.1','2001:db8:1::1']
def probe(pair):
 t,p=pair
 try:
  with socket.create_connection((t,p),2): pass
  return {'target':t,'port':p,'reachable':True}
 except OSError as e:
  return {'target':t,'port':p,'reachable':False,'errno':e.errno,'timeout':isinstance(e,TimeoutError)}
with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
 rows=list(pool.map(probe,[(t,p) for t in T for p in (22,9099)]))
print(json.dumps({'hostname':socket.gethostname(),'rows':rows}))
'''


def require_fixture():
    if os.geteuid() != 0:
        raise RuntimeError('root required; this is a disposable guest runner')
    s = MARKER.lstat()
    if not stat.S_ISREG(s.st_mode) or s.st_uid != 0 or s.st_mode & 0o022 or not MARKER.read_text().strip():
        raise RuntimeError('fixture marker must be root-owned, nonempty, regular and not writable by others')
    virt = subprocess.run(['systemd-detect-virt', '--vm'], text=True, capture_output=True, timeout=5)
    if virt.returncode or virt.stdout.strip() not in ('qemu', 'kvm'):
        raise RuntimeError('disposable QEMU/KVM guest required')
    if Path('/proc/1/comm').read_text().strip() != 'systemd':
        raise RuntimeError('real systemd PID 1 required')


def helper_modes(args):
    if args.peer_sshd:
        name = args.peer_hostname.encode('ascii')
        if ctypes.CDLL(None, use_errno=True).sethostname(name, len(name)):
            raise OSError(ctypes.get_errno(), 'sethostname')
        os.execv('/usr/sbin/sshd', ['/usr/sbin/sshd', '-D', '-e', '-f', args.peer_sshd])
    if args.serve_health:
        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(503 if Path(args.serve_health).exists() else 200)
                self.end_headers()
                self.wfile.write(b'fixture\n')
            def log_message(self, *unused):
                pass
        class Server(http.server.ThreadingHTTPServer):
            address_family = socket.AF_INET6
            def server_bind(self):
                self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
                super().server_bind()
        Server(('::', PORT), Handler).serve_forever()


class Trial:
    def __init__(self, args):
        self.args = args
        self.user = pwd.getpwuid(1000)
        self.root = Path(tempfile.mkdtemp(prefix='axis-network-fixture-', dir='/opt/axis-fixture'))
        self.root.chmod(0o755)
        self.run_id = self.root.name.rsplit('-', 1)[-1]
        self.units, self.namespaces, self.links, self.plans = [], [], [], []
        self.config = Path(self.user.pw_dir) / '.ssh/config'
        self.old_config = None
        self.config_installed = False
        self.injection_mounts = []
        self.timings = {}
        self.report = {'schema': 1, 'runtime_only': True, 'started_at': time.time(),
                       'fixture_directory': str(self.root), 'cases': [], 'commands': [],
                       'limitations': ['Combined retained-state write plus nft delete failure is not injected; hermetic coverage is not a live trial.']}

    def cmd(self, argv, check=True, timeout=35, record=True, input_text=None):
        p = subprocess.run([str(x) for x in argv], text=True, capture_output=True, timeout=timeout, input=input_text)
        result = {'argv': [str(x) for x in argv], 'returncode': p.returncode,
                  'stdout': p.stdout[-65536:], 'stderr': p.stderr[-16384:]}
        if record:
            self.report['commands'].append(result)
        if check and p.returncode:
            raise RuntimeError(json.dumps(result))
        return result

    def user_argv(self, args):
        return ['runuser', '-u', self.user.pw_name, '--', 'env',
                'HOME=' + self.user.pw_dir, 'AXIS_HOME=' + str(self.root / 'axis-home'),
                self.args.axis, 'network', *args]

    def axis(self, args, check=True):
        r = self.cmd(self.user_argv(args), check=check, timeout=145)
        try:
            r['json'] = json.loads(r['stdout'])
        except ValueError:
            r['json'] = None
        return r

    def write(self, path, text, mode=0o644, user=False):
        path.write_text(text)
        path.chmod(mode)
        if user:
            os.chown(path, self.user.pw_uid, self.user.pw_gid)

    def setup(self):
        # Refuse resource collisions: cleanup may remove only resources created below.
        if self.cmd(['ip', 'link', 'show', BRIDGE], check=False)['returncode'] == 0:
            raise RuntimeError('fixture bridge already exists')
        if any(t.get('table', {}).get('name', '').startswith('axis_guard_')
               for t in json.loads(self.cmd(['nft', '-j', 'list', 'tables'])['stdout'])['nftables']):
            raise RuntimeError('pre-existing AXIS guard; use a fresh VM')
        for tool in ('systemd-run', 'nft', 'ssh', 'sshd', 'ip', 'unshare', 'sudo'):
            self.cmd(['sh', '-c', 'command -v "$1"', 'fixture', tool])
        self.cmd(['systemctl', '--version'])
        self.cmd(['nft', '--version'])
        runtime_mount = self.cmd(['findmnt', '--json', '--target', '/run', '--output', 'TARGET,FSTYPE,OPTIONS'])
        mount_data = json.loads(runtime_mount['stdout'])['filesystems']
        self.report['runtime_mount'] = {'observation': runtime_mount,
                                        'noexec': len(mount_data) == 1 and mount_data[0]['target'] == '/run' and
                                        'noexec' in mount_data[0]['options'].split(',')}
        if not self.report['runtime_mount']['noexec']:
            raise RuntimeError('fixture requires /run mounted noexec to exercise the runtime regression')
        self.report['axis_sha256'] = hashlib.sha256(Path(self.args.axis).read_bytes()).hexdigest()
        self.report['axis_version'] = self.cmd([self.args.axis, 'version'])
        for p in (self.root / 'axis-home', self.root / 'plans'):
            p.mkdir(mode=0o700)
            os.chown(p, self.user.pw_uid, self.user.pw_gid)
        key = self.root / 'runner-key'
        self.cmd(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', key])
        os.chown(key, self.user.pw_uid, self.user.pw_gid)
        self.cmd(['ip', 'link', 'add', BRIDGE, 'type', 'bridge'])
        self.links.append(BRIDGE)
        self.cmd(['ip', 'addr', 'add', TARGETS[0] + '/24', 'dev', BRIDGE])
        self.cmd(['ip', '-6', 'addr', 'add', TARGETS[1] + '/64', 'dev', BRIDGE, 'nodad'])
        self.cmd(['ip', 'link', 'set', BRIDGE, 'up'])
        known, config = [], []
        Path('/run/sshd').mkdir(exist_ok=True)
        for i in (1, 2):
            ns, host, peer = 'axis-fixture-peer' + str(i), 'axfixh' + str(i), 'axfixp' + str(i)
            alias, addr = 'fixture-peer' + str(i), '192.0.2.' + str(10 + i)
            self.cmd(['ip', 'netns', 'add', ns])
            self.namespaces.append(ns)
            self.cmd(['ip', 'link', 'add', host, 'type', 'veth', 'peer', 'name', peer])
            self.links.append(host)
            self.cmd(['ip', 'link', 'set', peer, 'netns', ns])
            self.cmd(['ip', 'link', 'set', host, 'master', BRIDGE])
            self.cmd(['ip', 'link', 'set', host, 'up'])
            for command in (['link', 'set', 'lo', 'up'], ['addr', 'add', addr + '/24', 'dev', peer],
                            ['-6', 'addr', 'add', '2001:db8:1::' + str(10 + i) + '/64', 'dev', peer, 'nodad'],
                            ['link', 'set', peer, 'up']):
                self.cmd(['ip', '-n', ns, *command])
            hostkey = self.root / ('host-key-' + str(i))
            self.cmd(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', hostkey])
            known.append(alias + ' ' + hostkey.with_suffix('.pub').read_text().strip())
            sshdconfig = self.root / ('sshd-' + str(i) + '.conf')
            self.write(sshdconfig, '\n'.join(['Port 22', 'ListenAddress 0.0.0.0', 'ListenAddress ::',
                       'HostKey ' + str(hostkey), 'PidFile ' + str(self.root / ('sshd-' + str(i) + '.pid')),
                       'AuthorizedKeysFile ' + str(key) + '.pub', 'StrictModes yes',
                       'PasswordAuthentication no', 'KbdInteractiveAuthentication no',
                       'UsePAM yes', 'PermitRootLogin no', 'AllowUsers ' + self.user.pw_name, '']))
            unit = 'axis-fixture-' + self.run_id + '-peer' + str(i)
            self.start_unit(unit, ['ip', 'netns', 'exec', ns, 'unshare', '--uts',
                                  sys.executable, str(Path(__file__).resolve()), '--peer-sshd', str(sshdconfig),
                                  '--peer-hostname', alias + '.example'])
            config.append('\n'.join(['Host ' + alias, '  HostName ' + addr, '  HostKeyAlias ' + alias,
                          '  User ' + self.user.pw_name, '  IdentityFile ' + str(key), '  IdentitiesOnly yes',
                          '  StrictHostKeyChecking yes', '  UserKnownHostsFile ' + str(self.root / 'known_hosts'),
                          '  GlobalKnownHostsFile /dev/null', '  BatchMode yes', '']))
        self.write(self.root / 'known_hosts', '\n'.join(known) + '\n')
        self.config.parent.mkdir(mode=0o700, exist_ok=True)
        os.chown(self.config.parent, self.user.pw_uid, self.user.pw_gid)
        if self.config.is_symlink():
            raise RuntimeError('refuse symlinked runner SSH config')
        self.old_config = self.config.read_bytes() if self.config.exists() else None
        self.write(self.config, '\n'.join(config) + '\n' + (self.old_config or b'').decode(), 0o600, user=True)
        self.config_installed = True
        self.start_unit('axis-fixture-' + self.run_id + '-http',
                        [sys.executable, str(Path(__file__).resolve()), '--serve-health', str(self.root / 'unhealthy')])
        self.report['baseline_attempts'] = []
        def baseline():
            observation = self.reachability(False)
            self.report['baseline_attempts'].append({'observed_at': time.time(), **observation})
            return observation['passed']
        self.wait(baseline, 20, 'fixture baseline')

    def start_unit(self, name, argv):
        self.cmd(['systemd-run', '--quiet', '--unit=' + name, '--', *argv])
        self.units.append(name)

    def wait(self, predicate, seconds, label):
        deadline = time.monotonic() + seconds
        while True:
            if predicate():
                return
            if time.monotonic() >= deadline:
                raise RuntimeError('deadline waiting for ' + label)
            time.sleep(1)

    def reachability(self, blocked):
        rows = []
        for i in (1, 2):
            r = self.cmd(['runuser', '-u', self.user.pw_name, '--', 'ssh', '-oConnectTimeout=3',
                          '-oConnectionAttempts=1', 'fixture-peer' + str(i), 'python3 -c ' +
                          __import__('shlex').quote(PEER_PROBE)], check=False, timeout=12, record=False)
            try:
                data = json.loads(r['stdout'])
                valid = data['hostname'] == 'fixture-peer' + str(i) + '.example'
                expected_pairs = {(target, port) for target in TARGETS for port in (22, PORT)}
                actual_pairs = [(item['target'], item['port']) for item in data['rows']]
                valid &= len(actual_pairs) == 4 and set(actual_pairs) == expected_pairs
                valid &= r['returncode'] == 0
                for item in data['rows']:
                    expected = item['port'] == 22 or not blocked
                    valid &= item['reachable'] == expected
                    if blocked and item['port'] == PORT:
                        valid &= item.get('timeout', False) or item.get('errno') == 111
                rows.append({'peer': i, 'passed': bool(valid), 'observation': data})
            except (ValueError, KeyError, TypeError):
                rows.append({'peer': i, 'passed': False, 'command': r})
        local = False
        try:
            with socket.create_connection(('127.0.0.1', PORT), 2):
                local = True
        except OSError:
            pass
        return {'passed': local and all(r['passed'] for r in rows), 'local_tcp': local, 'peers': rows}

    def table_present(self, plan, record=True):
        result = self.cmd(['nft', '-j', 'list', 'tables'], record=record)
        listing = json.loads(result['stdout'])['nftables']
        if not isinstance(listing, list):
            raise RuntimeError('unparseable nft tables listing')
        present = any(row.get('table', {}).get('family') == 'inet' and
                      row.get('table', {}).get('name') == 'axis_guard_' + plan['id'] for row in listing)
        return present, result

    def snapshot(self, plan):
        present, listing = self.table_present(plan)
        nft = self.cmd(['nft', '-j', 'list', 'table', 'inet', 'axis_guard_' + plan['id']]) if present else None
        units = {}
        for kind in ('rollback', 'recovery', 'emergency'):
            for suffix in ('timer', 'service'):
                name = 'axis-network-guard-' + plan['id'] + '-' + kind + '.' + suffix
                r = self.cmd(['systemctl', 'show', name, '--property=LoadState,ActiveState,SubState', '--no-pager'], check=False)
                values = dict(line.split('=', 1) for line in r['stdout'].splitlines() if '=' in line)
                # systemctl may return nonzero for a GC'd transient unit. Only
                # explicit known not-found/inactive values establish disarm.
                known = (values.get('LoadState') in ('loaded', 'not-found') and
                         values.get('ActiveState') in ('active', 'activating', 'reloading', 'deactivating', 'inactive', 'failed') and
                         bool(values.get('SubState')))
                if r['returncode'] and values.get('LoadState') != 'not-found':
                    known = False
                if not known:
                    raise RuntimeError('unknown unit state: ' + json.dumps(r))
                units[kind + '.' + suffix] = values
        active = lambda key: units[key]['ActiveState'] in ('active', 'activating', 'reloading', 'deactivating')
        return {'table_present': present, 'tables_listing': listing, 'nft': nft, 'units': units,
                'rollback_active': active('rollback.timer') or active('rollback.service'),
                'recovery_active': any(active(k + '.' + s) for k in ('recovery', 'emergency') for s in ('timer', 'service'))}

    def plan(self, name):
        path = self.root / 'plans' / (name + '.json')
        args = ['plan', '--port', str(PORT), '--rollback-seconds', '60', '--out', str(path),
                '--health-url', 'http://127.0.0.1:9099/health']
        for target in TARGETS:
            args += ['--target', target]
        for i in (1, 2):
            args += ['--peer', 'fixture-peer' + str(i)]
        r = self.axis(args)
        p = r['json']
        if not p or p.get('uid') != 1000:
            raise RuntimeError('plan was not generated by normal UID1000')
        self.plans.append((path, p))
        return path, p

    def operation(self, op, path, plan, *extra, check=True):
        return self.axis([op, str(path), '--confirm', plan['digest'], *extra], check=check)

    def check(self, case, name, passed, evidence=None):
        case['checks'].append({'name': name, 'passed': bool(passed), 'evidence': evidence})
        if not passed:
            raise RuntimeError('failed check: ' + name)

    def applied(self, case, path, plan):
        apply_started = time.time()
        r = self.operation('apply', path, plan)
        apply_finished = time.time()
        record = json.loads((Path('/run/axis-network-guards') / (plan['id'] + '.json')).read_text())
        deadline = datetime.datetime.fromisoformat(record['deadline'].replace('Z', '+00:00')).timestamp()
        self.check(case, 'root deadline matches actual apply window',
                   record['plan']['id'] == plan['id'] and record['plan']['digest'] == plan['digest'] and
                   apply_started + plan['rollback_seconds'] - 2 <= deadline <= apply_finished + plan['rollback_seconds'] + 2,
                   {'apply_started': apply_started, 'apply_finished': apply_finished, 'deadline': deadline})
        self.timings[plan['id']] = {'not_before': deadline, 'timer_kind': 'rollback'}
        self.check(case, 'normal-user apply exits pending', r['json'].get('state') == 'applied-pending-verification', r)
        snap = self.snapshot(plan)
        self.check(case, 'live owned table and independent rollback timer', snap['table_present'] and snap['rollback_active'], snap)
        reach = self.reachability(True)
        self.check(case, 'both peers both families blocked; control22 and loopback succeed', reach['passed'], reach)
        return time.monotonic()

    def expired(self, case, plan):
        self.wait(lambda: not self.table_present(plan, record=False)[0], 85, 'independent rollback')
        removed_observed = time.time()
        snap = self.snapshot(plan)
        timing = self.timings[plan['id']]
        self.check(case, 'kernel removal occurs after conservative timer deadline',
                   not snap['table_present'] and removed_observed >= timing['not_before'] - 2,
                   {'snapshot': snap, 'removed_observed_at': removed_observed, **timing})
        unit = 'axis-network-guard-' + plan['id'] + '-' + timing['timer_kind'] + '.service'
        journal_deadline = time.monotonic() + 15.0
        journal = None
        worker_completions = []
        while True:
            journal = self.cmd(['journalctl', '-b', '-u', unit, '--no-pager', '-n', '100', '--output=json'])
            worker_completions = []
            for line in journal['stdout'].splitlines():
                try:
                    entry = json.loads(line)
                    message = json.loads(entry['MESSAGE'])
                    timestamp = int(entry['__REALTIME_TIMESTAMP']) / 1000000
                    if (entry.get('_SYSTEMD_UNIT') == unit and message.get('id') == plan['id'] and
                            message.get('state') == 'rolled-back' and message.get('table_present') is False and
                            timestamp >= timing['not_before'] - 2):
                        worker_completions.append({'timestamp': timestamp, 'worker': message})
                except (ValueError, TypeError, KeyError):
                    continue
            if worker_completions or time.monotonic() >= journal_deadline:
                break
            time.sleep(0.25)
        self.check(case, 'real independent timer service reports completed rollback',
                   bool(worker_completions), {'unit': unit, 'journal': journal, 'worker_completions': worker_completions})
        reach = self.reachability(False)
        self.check(case, 'external connectivity restored on both families', reach['passed'], reach)

    def run_case(self, name, function):
        case = {'name': name, 'checks': [], 'started_at': time.time(), 'passed': False}
        self.report['cases'].append(case)
        try:
            path, plan = self.plan(name)
            function(case, path, plan)
            case['passed'] = True
        except Exception as e:
            case['error'] = str(e)
            raise
        finally:
            case['finished_at'] = time.time()

    @staticmethod
    def process_identity(pid):
        """Read stable identity fields without collecting command arguments."""
        try:
            proc = Path('/proc') / str(pid)
            fields = (proc / 'stat').read_text().rsplit(')', 1)[1].split()
            status = (proc / 'status').read_text().splitlines()
            uid = next(line.split()[1:] for line in status if line.startswith('Uid:'))
            return {'pid': pid, 'ppid': int(fields[1]), 'pgid': int(fields[2]),
                    'session': int(fields[3]), 'state': fields[0], 'start_ticks': int(fields[19]),
                    'effective_uid': int(uid[1]), 'executable': os.readlink(proc / 'exe')}
        except (FileNotFoundError, ProcessLookupError, PermissionError):
            return None

    def candidate_descendants(self, parent):
        processes = {}
        for proc in Path('/proc').iterdir():
            if proc.name.isdigit():
                identity = self.process_identity(int(proc.name))
                if identity:
                    processes[identity['pid']] = identity
        descendants, frontier = [], [parent]
        while frontier:
            children = [identity for identity in processes.values() if identity['ppid'] in frontier]
            descendants.extend(children)
            frontier = [identity['pid'] for identity in children]
        executable = str(Path(self.args.axis).resolve())
        return [identity for identity in descendants
                if identity['effective_uid'] == 1000 and identity['executable'] == executable
                and identity['state'] not in ('Z', 'X')]

    def same_client_alive(self, identity):
        current = self.process_identity(identity['pid'])
        return bool(current and current['start_ticks'] == identity['start_ticks']
                    and current['state'] not in ('Z', 'X'))

    def run(self):
        def expiry(case, path, plan):
            self.applied(case, path, plan)
            self.expired(case, plan)
        self.run_case('automatic-rollback-after-exit', expiry)

        def keep(case, path, plan):
            applied = self.applied(case, path, plan)
            r = self.operation('verify', path, plan, '--keep')
            self.check(case, 'real peer and health verification retains guard', r['json'].get('state') == 'verified-runtime', r)
            # Wait past the ORIGINAL 60s deadline, irrespective of probe duration.
            while time.monotonic() < applied + 66:
                time.sleep(max(0, min(1, applied + 66 - time.monotonic())))
            snap, reach = self.snapshot(plan), self.reachability(True)
            self.check(case, 'retained beyond original deadline with all recovery disarmed',
                       snap['table_present'] and not snap['rollback_active'] and not snap['recovery_active'] and reach['passed'],
                       {'snapshot': snap, 'reachability': reach})
            r = self.operation('rollback', path, plan)
            self.check(case, 'manual rollback reports removal', r['json'].get('state') == 'rolled-back', r)
            snap, reach = self.snapshot(plan), self.reachability(False)
            self.check(case, 'manual rollback removes exact table and restores peers', not snap['table_present'] and reach['passed'],
                       {'snapshot': snap, 'reachability': reach})
            snapshot = Path('/var/lib/axis-network-guard-workers') / plan['id'] / 'axis'
            info = snapshot.lstat()
            self.check(case, 'root-owned executable snapshot survives manual rollback',
                       stat.S_ISREG(info.st_mode) and info.st_uid == 0 and bool(info.st_mode & 0o100) and
                       not info.st_mode & 0o022, {'path': str(snapshot), 'uid': info.st_uid, 'mode': oct(stat.S_IMODE(info.st_mode))})
            record = Path('/run/axis-network-guards') / (plan['id'] + '.json')
            moved = record.with_suffix('.fixture-saved')
            record.rename(moved)
            try:
                request = {'operation': 'inspect', 'id': plan['id'], 'confirm': plan['digest'], 'plan': plan}
                result = self.cmd(['env', '-u', 'SUDO_UID', '-u', 'SUDO_USER', '-u', 'SUDO_GID', str(snapshot),
                                   'network', '_worker', '--operation', 'inspect', '--id', plan['id']],
                                  check=False, input_text=json.dumps(request))
                worker = json.loads(result['stdout'])
                self.check(case, 'surviving snapshot cannot authorize inspect without matching runtime record',
                           result['returncode'] != 0 and worker.get('id') == plan['id'] and
                           str(record) in worker.get('error', '') and 'no such file or directory' in worker.get('error', '').lower(), result)
            finally:
                moved.rename(record)
        self.run_case('verify-keep-and-manual-rollback', keep)

        def failed(case, path, plan):
            self.applied(case, path, plan)
            flag = self.root / 'unhealthy'
            flag.touch()
            started = time.monotonic()
            try:
                r = self.operation('verify', path, plan, '--keep', check=False)
            finally:
                flag.unlink()
            snap = self.snapshot(plan)
            health = (r.get('json') or {}).get('observations', {}).get('health', [])
            self.check(case, 'actual configured health GET observed HTTP503',
                       len(health) == 1 and health[0].get('url') == 'http://127.0.0.1:9099/health' and
                       health[0].get('status') == 503, health)
            self.check(case, 'health503 verification fails and immediately rolls back',
                       r['returncode'] != 0 and r['json'].get('state') == 'rolled-back' and
                       not snap['table_present'] and time.monotonic() - started < 45,
                       {'receipt': r, 'snapshot': snap, 'elapsed_seconds': time.monotonic() - started})
            reach = self.reachability(False)
            self.check(case, 'failed verification restores peer connectivity', reach['passed'], reach)
        self.run_case('failed-verification-immediate-rollback', failed)

        def killed(case, path, plan):
            self.applied(case, path, plan)
            stdout, stderr = self.root / 'killed-client.stdout', self.root / 'killed-client.stderr'
            with stdout.open('w') as out, stderr.open('w') as err:
                p = subprocess.Popen(self.user_argv(['verify', str(path)]), stdout=out, stderr=err, start_new_session=True)
                client = None
                try:
                    deadline = time.monotonic() + 5
                    candidates = []
                    while time.monotonic() < deadline and p.poll() is None:
                        candidates = self.candidate_descendants(p.pid)
                        if candidates:
                            break
                        time.sleep(.05)
                    self.check(case, 'identified exactly one live UID1000 candidate client',
                               len(candidates) == 1, {'wrapper_pid': p.pid, 'candidates': candidates})
                    client = candidates[0]
                    self.check(case, 'candidate identity still live immediately before SIGKILL',
                               self.same_client_alive(client), client)
                    # Signal the observed frontend, irrespective of runuser/PAM
                    # process groups. The independent systemd timer is unaffected.
                    os.kill(client['pid'], signal.SIGKILL)
                    self.wait(lambda: not self.same_client_alive(client), 5, 'candidate SIGKILL death')
                    after = self.process_identity(client['pid'])
                    self.check(case, 'exact candidate frontend died after SIGKILL',
                               not self.same_client_alive(client), {'before': client, 'after': after})
                    try:
                        p.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        pass  # Wrapper cleanup below is independent of client proof.
                finally:
                    if client and self.same_client_alive(client):
                        os.kill(client['pid'], signal.SIGKILL)
                    if p.poll() is None:
                        try:
                            os.killpg(p.pid, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                        p.wait(timeout=10)
            snap = self.snapshot(plan)
            self.check(case, 'SIGKILL leaves guard pending and independent timer armed', snap['table_present'] and snap['rollback_active'], snap)
            self.expired(case, plan)
        self.run_case('killed-client-independent-rollback', killed)
        self.run_case('noexec-snapshot-refused', self.noexec_snapshot)
        if self.args.fault_injection:
            self.run_case('retained-write-and-delete-failure', self.fault_injection)

    def noexec_snapshot(self, case, path, plan):
        directory = Path('/var/lib/axis-network-guard-workers')
        directory.mkdir(mode=0o700, exist_ok=True)
        info = directory.lstat()
        self.check(case, 'snapshot directory is private and root-owned',
                   stat.S_ISDIR(info.st_mode) and info.st_uid == 0 and stat.S_IMODE(info.st_mode) == 0o700)
        self.cmd(['mount', '--bind', directory, directory])
        self.injection_mounts.append(str(directory))
        try:
            self.cmd(['mount', '-o', 'remount,bind,noexec', directory])
            mount = self.cmd(['findmnt', '--json', '--target', directory, '--output', 'TARGET,FSTYPE,OPTIONS'])
            data = json.loads(mount['stdout'])['filesystems']
            self.check(case, 'snapshot filesystem is actually noexec',
                       len(data) == 1 and 'noexec' in data[0]['options'].split(','), mount)
            result = self.operation('apply', path, plan, check=False)
            worker = (result.get('json') or {}).get('worker', {})
            self.check(case, 'apply refuses noexec worker snapshot before arming or mutation',
                       result['returncode'] != 0 and 'snapshot filesystem is noexec' in worker.get('error', ''), result)
            snap, reach = self.snapshot(plan), self.reachability(False)
            self.check(case, 'noexec refusal leaves no owned table or active timer and preserves baseline',
                       not snap['table_present'] and not snap['rollback_active'] and not snap['recovery_active'] and reach['passed'],
                       {'snapshot': snap, 'reachability': reach})
        finally:
            self.unmount_injections()

    def fault_injection(self, case, path, plan):
        """Bind mounts only; never rename or overwrite a guest package executable."""
        self.applied(case, path, plan)
        nft = Path(shutil.which('nft')).resolve()
        injection_dir = Path('/opt/axis-fixture') / ('fault-' + self.run_id)
        injection_dir.mkdir(mode=0o755)
        original = injection_dir / 'nft-original'
        shutil.copy2(nft, original)
        original.chmod(0o755)
        wrapper = injection_dir / 'nft-wrapper'
        ready, resume = self.root / 'injection-ready', self.root / 'injection-resume'
        delete_log = self.root / 'injected-delete-failures'
        # The production resolver uses trusted absolute paths, so PATH injection
        # cannot exercise this path. Mount a root-owned delegate over this VM's nft.
        code = """#!/usr/bin/python3
import os,pathlib,subprocess,sys,time
original,table,timer,ready,resume,log=CONSTANTS
args=sys.argv[1:]
if args==['delete','table','inet',table]:
 with open(log,'a') as f: f.write('delete rejected\\n')
 print('fixture injected owned-table delete failure',file=sys.stderr)
 sys.exit(1)
if args==['--json','list','table','inet',table] and not pathlib.Path(ready).exists():
 state=subprocess.run(['/usr/bin/systemctl','show',timer,'--property=ActiveState','--value'],capture_output=True,text=True,timeout=2)
 if state.stdout.strip()=='active':
  pathlib.Path(ready).touch()
  deadline=time.monotonic()+7
  while not pathlib.Path(resume).exists():
   if time.monotonic()>deadline: sys.exit(73)
   time.sleep(.02)
os.execv(original,[original,*args])
"""
        values = (str(original), 'axis_guard_' + plan['id'],
                  'axis-network-guard-' + plan['id'] + '-recovery.timer',
                  str(ready), str(resume), str(delete_log))
        self.write(wrapper, code.replace('CONSTANTS', repr(values)), 0o755)
        self.cmd(['mount', '--bind', wrapper, nft])
        self.injection_mounts.append(str(nft))
        runtime = '/run/axis-network-guards'
        outpath, errpath = self.root / 'fault-client.stdout', self.root / 'fault-client.stderr'
        with outpath.open('w') as out, errpath.open('w') as err:
            recovery_request_started = time.time()
            self.timings[plan['id']] = {'not_before': recovery_request_started + 60, 'timer_kind': 'recovery',
                                        'recovery_request_started': recovery_request_started}
            p = subprocess.Popen(self.user_argv(['verify', str(path), '--keep', '--confirm', plan['digest']]),
                                 stdout=out, stderr=err, start_new_session=True)
            try:
                self.wait(ready.exists, 15, 'keep recovery timer and kernel gate')
                self.cmd(['mount', '--bind', runtime, runtime])
                self.injection_mounts.append(runtime)
                self.cmd(['mount', '-o', 'remount,bind,ro', runtime])
                resume.touch()
                p.wait(timeout=30)
                try:
                    receipt = json.loads(outpath.read_text())
                except ValueError:
                    receipt = None
                snap = self.snapshot(plan)
                state_write_failed = 'read-only file system' in outpath.read_text().lower()
                self.check(case, 'real retained-state write plus own-table deletion fail with recovery armed',
                           p.returncode != 0 and receipt and receipt.get('state') == 'rollback-failed' and
                           state_write_failed and delete_log.exists() and snap['table_present'] and snap['recovery_active'],
                           {'returncode': p.returncode, 'receipt': receipt, 'snapshot': snap,
                            'state_write_failure_observed': state_write_failed,
                            'delete_failure_count': len(delete_log.read_text().splitlines()) if delete_log.exists() else 0})
            finally:
                resume.touch()
                if p.poll() is None:
                    os.killpg(p.pid, signal.SIGKILL)
                    p.wait(timeout=10)
                self.unmount_injections()
        self.expired(case, plan)
        self.report['limitations'] = []

    def unmount_injections(self):
        while self.injection_mounts:
            target = self.injection_mounts[-1]
            self.cmd(['umount', target])
            self.injection_mounts.pop()

    def failure_diagnostics(self):
        """Capture service evidence before cleanup stops or unloads fixture units."""
        evidence = {'observed_at': time.time(), 'fixture_units': {}}
        for unit in self.units:
            entries = {}
            for label, command in (
                ('state', ['systemctl', 'show', unit + '.service',
                           '--property=LoadState,ActiveState,SubState,Result,ExecMainCode,ExecMainStatus', '--no-pager']),
                ('journal', ['journalctl', '-b', '-u', unit + '.service',
                             '--no-pager', '-n', '80', '--output=short-monotonic']),
            ):
                try:
                    entries[label] = self.cmd(command, check=False, timeout=10, record=False)
                except Exception as e:
                    entries[label] = {'error': str(e)}
            evidence['fixture_units'][unit] = entries
        # Preserve SSH errors and all actual probe rows rather than just reporting
        # that the retry deadline expired. No private keys enter these outputs.
        try:
            evidence['reachability'] = self.reachability(False)
        except Exception as e:
            evidence['reachability'] = {'error': str(e)}
        self.report['failure_diagnostics'] = evidence

    def cleanup(self):
        errors = []
        try:
            self.unmount_injections()
        except Exception as e:
            errors.append(str(e))
        for path, plan in self.plans:
            try:
                if self.snapshot(plan)['table_present']:
                    self.operation('rollback', path, plan)
            except Exception as e:
                errors.append(str(e))
        for unit in reversed(self.units):
            try:
                r = self.cmd(['systemctl', 'stop', unit + '.service'], check=False)
                if r['returncode']:
                    errors.append('fixture service cleanup failed: ' + unit)
            except Exception as e:
                errors.append(str(e))
        for ns in reversed(self.namespaces):
            r = self.cmd(['ip', 'netns', 'delete', ns], check=False)
            if r['returncode']:
                errors.append('namespace cleanup failed: ' + ns)
        for link in reversed(self.links):
            if self.cmd(['ip', 'link', 'show', link], check=False)['returncode'] == 0:
                # Namespace destruction may remove a veth between show and
                # delete. Judge cleanup by a successful final inventory.
                self.cmd(['ip', 'link', 'delete', link], check=False)
        try:
            inventory = self.cmd(['ip', '-j', 'link', 'show'])
            remaining = {row['ifname'] for row in json.loads(inventory['stdout'])}
            self.report['cleanup_link_inventory'] = inventory
            for link in self.links:
                if link in remaining:
                    errors.append('link cleanup failed: ' + link)
        except Exception as e:
            errors.append('final link inventory failed: ' + str(e))
        try:
            if self.config_installed:
                if self.old_config is None:
                    self.config.unlink()
                else:
                    self.config.write_bytes(self.old_config)
                    self.config.chmod(0o600)
                    os.chown(self.config, self.user.pw_uid, self.user.pw_gid)
        except Exception as e:
            errors.append('runner SSH config restoration: ' + str(e))
        # Attempt every private-key removal even if another cleanup step failed.
        for key in [self.root / 'runner-key', self.root / 'host-key-1', self.root / 'host-key-2']:
            try:
                if key.exists():
                    key.unlink()
            except Exception as e:
                errors.append('ephemeral private-key cleanup: ' + str(e))
        self.report['cleanup_errors'] = errors
        if errors:
            self.report['passed'] = False


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--axis', default='/usr/local/bin/axis')
    parser.add_argument('--output', default='/var/tmp/axis-network-results.json')
    parser.add_argument('--fault-injection', action='store_true',
                        help='also bind-mount guest-only nft delegate and read-only root state to exercise recovery')
    parser.add_argument('--peer-sshd', help=argparse.SUPPRESS)
    parser.add_argument('--peer-hostname', default='fixture-peer.example', help=argparse.SUPPRESS)
    parser.add_argument('--serve-health', help=argparse.SUPPRESS)
    args = parser.parse_args()
    require_fixture()
    helper_modes(args)
    output = Path(args.output)
    if not output.is_absolute() or output.exists() or output.is_symlink() or not output.parent.is_dir():
        raise RuntimeError('--output must name a new absolute file in an existing directory')
    trial = Trial(args)
    try:
        trial.setup()
        trial.run()
        trial.report['passed'] = all(c['passed'] for c in trial.report['cases']) and len(trial.report['cases']) == (6 if args.fault_injection else 5)
    except Exception as e:
        trial.report['passed'] = False
        trial.report['error'] = str(e)
        trial.report['traceback'] = traceback.format_exc()
        try:
            trial.failure_diagnostics()
        except Exception as diagnostic_error:
            trial.report['failure_diagnostics_error'] = str(diagnostic_error)
    finally:
        try:
            trial.cleanup()
        except Exception as e:
            trial.report['passed'] = False
            trial.report['cleanup_exception'] = str(e)
        trial.report['finished_at'] = time.time()
        output = Path(args.output)
        fd = os.open(output, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, 'w') as f:
            json.dump(trial.report, f, indent=2)
            f.write('\n')
        print(json.dumps({'passed': trial.report['passed'], 'results': str(output),
                          'cases': [{'name': c['name'], 'passed': c['passed']} for c in trial.report['cases']]}))
    return 0 if trial.report['passed'] else 1


if __name__ == '__main__':
    sys.exit(main())
