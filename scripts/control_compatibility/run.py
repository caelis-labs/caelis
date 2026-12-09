import os, json, subprocess, time, urllib.request, threading, http.server, socket, sys, pathlib, hashlib
import argparse, sqlite3, tempfile
from contextlib import closing
sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[1]))
from smoke_cleanup import handle_termination, foreground_store, foreground_host

parser = argparse.ArgumentParser(description='Verify current Control restart, optionally interoperability with a compatible peer ref.')
parser.add_argument('--peer-ref', help='Optional local ref implementing the unified Session protocol and compatible Store schema')
parser.add_argument('--legacy-profile-peer', action='store_true',
                    help='Require the peer to create the archived applications-directory format')
parser.add_argument('--output', help='New evidence directory; created privately if omitted')
parser.add_argument('--keep-stores', action='store_true', help='Retain full case Stores after shutdown')
args = parser.parse_args()
if args.legacy_profile_peer and not args.peer_ref:
    parser.error('--legacy-profile-peer requires --peer-ref')
handle_termination()
repo = pathlib.Path(__file__).resolve().parents[2]
root = pathlib.Path(args.output).resolve() if args.output else pathlib.Path(tempfile.mkdtemp(prefix='caelis-control-compat-'))
if args.output:
    root.mkdir(mode=0o700, parents=True, exist_ok=False)
print('Evidence:', root, flush=True)
sources = [('current', repo)]
peer_sha = None
if args.peer_ref:
    peer = root / 'peer'
    peer.mkdir(mode=0o700)
    peer_sha = subprocess.check_output(['git', 'rev-parse', '--verify', args.peer_ref + '^{commit}'], cwd=repo, text=True).strip()
    archive = root / 'peer.tar'
    with archive.open('wb') as output:
        subprocess.run(['git', 'archive', peer_sha], cwd=repo, stdout=output, check=True)
    subprocess.run(['tar', '-xf', str(archive), '-C', str(peer)], check=True)
    archive.unlink()
    schema = json.loads((peer / 'api/control/v1/openapi.json').read_text())
    if '/sessions/{session_id}/profile' not in schema['paths']:
        raise RuntimeError('Peer predates the unified Session protocol; legacy binary compatibility is outside this matrix')
    sources.append(('peer', peer))
def binary_path(name):
    return root / (name + ('.exe' if os.name == 'nt' else ''))


build_env = dict(os.environ, GOWORK='off')
for name, source in sources:
    subprocess.run([sys.executable, 'scripts/prepare_builtin_dtw.py', '--cache-dir',
                    str(repo / '.tmp/cache/builtin-dtw')], cwd=source, env=build_env, check=True)
    probe = repo / 'scripts/control_compatibility'
    for kind, files in [('host', ['./cmd/caelis']), ('client', [str(probe / 'main.go'), str(probe / 'session_lifecycle.go')])]:
        subprocess.run(['go', 'build', '-o', str(binary_path(name + '-' + kind)), *files], cwd=source, env=build_env, check=True)
files = subprocess.check_output(['git','ls-files','--cached','--others','--exclude-standard','-z'],cwd=repo).split(b'\0')
file_hashes = {os.fsdecode(name): hashlib.sha256((repo / os.fsdecode(name)).read_bytes()).hexdigest() for name in files if name and (repo / os.fsdecode(name)).is_file()}
(root / 'sources.json').write_text(json.dumps({'peer': peer_sha, 'current': subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=repo, text=True).strip(), 'current_files': file_hashes}, indent=2))

class Provider(http.server.BaseHTTPRequestHandler):

    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        with open(root / 'provider-requests.jsonl', 'a') as f:
            f.write(json.dumps(body) + '\n')
        rollback = 'MATRIX_AFTER_ROLLBACK' in json.dumps(body.get('input', []))
        call = 'matrix-rollback-call' if rollback else 'matrix-call'
        result = 'MATRIX_ROLLBACK_RESULT' if rollback else 'MATRIX_CODE_RESULT'
        if rollback:
            names = {tool.get('name') for tool in body.get('tools', [])}
            if 'js_exec' not in names or names & {'RunCommand', 'Read', 'Write', 'Edit'}:
                self.send_error(400, 'The legacy Host did not apply the tools-only Profile')
                return
        results = [item for item in body.get('input', []) if item.get('type') == 'function_call_output' and item.get('call_id') == call]
        if results:
            if not any(result in json.dumps(item.get('output')) for item in results):
                self.send_error(400, 'The expected Code Mode result did not reach the provider')
                return
            output = {'id': 'matrix-message', 'type': 'message', 'role': 'assistant', 'content': [{'type': 'output_text', 'text': 'MATRIX_FINAL'}]}
            events = [{'type': 'response.output_text.delta', 'item_id': 'matrix-message', 'output_index': 0, 'delta': 'MATRIX_FINAL'}]
        else:
            output = {'id': 'matrix-tool', 'type': 'function_call', 'call_id': call, 'name': 'js_exec', 'arguments': json.dumps({'code': 'return "MATRIX_" + ' + json.dumps(result.removeprefix('MATRIX_')) + ';'})}
            events = [{'type': 'response.output_item.added', 'output_index': 0, 'item': {k: v for k, v in output.items() if k != 'arguments'}}, {'type': 'response.function_call_arguments.delta', 'item_id': 'matrix-tool', 'output_index': 0, 'delta': output['arguments']}]
        events.append({'type': 'response.completed', 'response': {'model': body['model'], 'status': 'completed', 'output': [output]}})
        payload = ''.join(('data: ' + json.dumps(event) + '\n\n' for event in events))
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream')
        self.send_header('Content-Length', str(len(payload)))
        self.end_headers()
        self.wfile.write(payload.encode())
provider = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Provider)
threading.Thread(target=provider.serve_forever, daemon=True).start()
provider_url = 'http://127.0.0.1:' + str(provider.server_port)
env = {k: v for k, v in os.environ.items() if not k.startswith('CAELIS_')}

def run_pair(name, client, host, replacements):
    case = root / name
    case.mkdir(exist_ok=False)
    (case / 'home').mkdir(mode=0o700)
    case_env = dict(env, HOME=str(case / 'home'), XDG_CONFIG_HOME=str(case / 'home' / '.config'))
    for directory in ['workspace', 'restart-workspace', 'Notebook 空 格']:
        (case / directory).mkdir(mode=0o700)
    with foreground_store(case / 'store', args.keep_stores):
        run_phases(case, case_env, name, client, host, replacements)


def run_phases(case, case_env, name, client, host, replacements):
    for index, (binary, phase) in enumerate([(host, 'create')] + [(x, 'observe') for x in replacements]):
        policy = 'current' if binary == 'current-host' else ('legacy' if args.legacy_profile_peer else '')
        if index == 1 and host == 'peer-host' and args.legacy_profile_peer:
            strand_notebook_receipt(case / 'store')
        rollback = index == 1 and name == 'current-store-legacy-host'
        resume = index == 1 and (policy == 'current' or rollback)
        probe_env = dict(case_env, MATRIX_WORKSPACE_POLICY=policy, MATRIX_RESUME='1' if resume else '',
                         MATRIX_ROLLBACK='1' if rollback else '')
        requests = root / 'provider-requests.jsonl'
        previous_requests = requests.stat().st_size if requests.exists() else 0
        with socket.socket() as s:
            s.bind(('127.0.0.1', 0))
            port = s.getsockname()[1]
        origin = 'http://127.0.0.1:' + str(port)
        # Let the real Host create or reload the token with the native file
        # protection contract. chmod alone cannot secure a Windows DACL.
        command = [str(binary_path(binary)), 'serve', '--store-dir', str(case / 'store'), '--listen', f'127.0.0.1:{port}', '--control-token-file', str(case / 'host.token')]
        with (case / f'host-{index}.log').open('w') as log, foreground_host(
                command, store=case / 'store', cwd=case / ('workspace' if index == 0 else 'restart-workspace'),
                env=case_env, log=log) as process:
            ready = False
            for _ in range(150):
                if process.poll() is not None:
                    raise RuntimeError('Host exited: ' + (case / f'host-{index}.log').read_text(encoding='utf-8', errors='replace')[-3000:])
                try:
                    request = urllib.request.Request(origin + '/api/control/v1/initialize', headers={'Authorization': 'Bearer ' + (case / 'host.token').read_text().strip()})
                    with urllib.request.urlopen(request, timeout=0.2) as r:
                        ready = r.status == 200
                    if ready:
                        break
                except Exception:
                    time.sleep(0.1)
            if not ready:
                raise RuntimeError('Host did not become ready')
            result = subprocess.run([str(binary_path(client)), origin, str(case), provider_url, phase], env=probe_env, capture_output=True, encoding='utf-8', errors='replace', timeout=60)
            (case / f'client-{index}.log').write_text(result.stdout + result.stderr, encoding='utf-8')
            print(name, binary, phase, result.returncode, result.stdout, result.stderr, flush=True)
            if result.returncode:
                raise RuntimeError('client failed')
            (case / f'evidence-{phase}-{index}.json').write_bytes((case / f'evidence-{phase}.json').read_bytes())
        if phase == 'observe':
            with requests.open('rb') as body:
                body.seek(previous_requests)
                new_requests = body.read()
            if rollback:
                observations = [json.loads(line) for line in new_requests.splitlines()]
                if len(observations) != 2 or not all(marker in new_requests for marker in (
                        b'MATRIX_AFTER_ROLLBACK', b'MATRIX_CONFIG', b'MATRIX_CODE_RESULT', b'MATRIX_ROLLBACK_RESULT')):
                    raise RuntimeError('The legacy Host did not execute and recover Code Mode under the original Profile')
            elif resume:
                if len(new_requests.splitlines()) != 1 or not all(marker in new_requests for marker in (
                        b'MATRIX_AFTER_RESTART', b'MATRIX_CONFIG', b'MATRIX_CODE_RESULT')):
                    raise RuntimeError('The first new model request did not contain its recovered context')
            elif new_requests:
                raise RuntimeError('Passive receipt/reconnect verification dispatched a provider request')


def strand_notebook_receipt(store):
    # Reproduce a Host exit after durable Session/profile creation and before
    # finalizing just this ledger entry. All domain and intent bytes are from
    # the stopped peer process. The other create receipt stays complete.
    with closing(sqlite3.connect(store / 'control/control.sqlite')) as db, db:
        operation = ('create-notebook',)
        saved = db.execute('SELECT record_json FROM control_operations WHERE operation_id=?', operation).fetchone()
        record = json.loads(saved[0])
        if record.pop('result')['outcome'] != 'committed':
            raise RuntimeError('The peer did not create the Notebook Session')
        record.pop('retain_until', None)
        db.execute("UPDATE control_operations SET record_json=?, outcome='', retain_until_ns=0 WHERE operation_id=?",
                   (json.dumps(record).encode(), *operation))


try:
    run_pair('current-restart', 'current-client', 'current-host', ['current-host'])
    if args.peer_ref:
        run_pair('peer-client-current-host', 'peer-client', 'current-host', ['current-host'])
        run_pair('current-client-peer-host', 'current-client', 'peer-host', ['current-host', 'peer-host'])
    if args.legacy_profile_peer:
        run_pair('current-store-legacy-host', 'current-client', 'current-host', ['peer-host'])
    manifest = {name + '-' + kind: hashlib.sha256(binary_path(name + '-' + kind).read_bytes()).hexdigest() for name, _ in sources for kind in ['host','client']}
    (root / 'binary-hashes.json').write_text(json.dumps(manifest, indent=2))
    print('MATRIX PASS', flush=True)
finally:
    provider.shutdown()
