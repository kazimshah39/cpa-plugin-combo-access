#!/usr/bin/env python3
"""Exercise the release artifact with mock models in Docker or a native CPA process."""
import contextlib
import hashlib
import http.server
import json
import os
import pathlib
import secrets
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import urllib.request
import urllib.error

root = pathlib.Path(__file__).resolve().parents[1]
image = os.environ.get('CPA_TEST_IMAGE', 'eceasy/cli-proxy-api@sha256:29717a242f16aa12256b36a2d86f5ac7bbfe2dd002f23ce66eeb27fddbc096c0')
artifact = pathlib.Path(os.environ.get('CPA_TEST_ARTIFACT', root / 'dist/cpa-combo-access-v0.1.13.so'))
name = 'cpa-combo-test-' + secrets.token_hex(5)
calls = []
base = '/v0/management/plugins/cpa-combo-access'
resource = '/v0/resource/plugins/cpa-combo-access'
native_host = os.environ.get('CPA_TEST_HOST')
platform = os.environ.get('CPA_TEST_PLATFORM', 'linux/amd64')
store_url = os.environ.get('CPA_TEST_STORE_URL')
if native_host:
    native_host = pathlib.Path(native_host).resolve(strict=True)
    assert store_url or 'CPA_TEST_ARTIFACT' in os.environ, 'Set CPA_TEST_ARTIFACT for a native test.'


class Mock(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['content-length'])))
        model = body['model']
        calls.append(model)
        if model == 'primary' or (model == 'shared' and self.path.startswith('/backup/')):
            return self.send(429, {'error': {'message': 'rate limit', 'type': 'rate_limit_error'}})
        if model == 'bad':
            return self.send(400, {'error': {'message': 'invalid request', 'type': 'invalid_request_error'}})
        if body.get('stream'):
            self.send_response(200)
            self.send_header('Content-Type', 'text/event-stream')
            self.end_headers()
            chunk = {'id': 'mock', 'object': 'chat.completion.chunk', 'created': 1, 'model': model, 'choices': [{'index': 0, 'delta': {'role': 'assistant', 'content': 'mock output'}, 'finish_reason': None}]}
            self.wfile.write(b'data: ' + json.dumps(chunk).encode() + b'\n\n')
            self.wfile.flush()
            if model == 'cut':
                time.sleep(.25)
                self.wfile.write(b'data: {"error":{"message":"upstream unavailable","type":"server_error","code":"unavailable"}}\n\n')
            else:
                chunk['choices'] = [{'index': 0, 'delta': {}, 'finish_reason': 'stop'}]
                self.wfile.write(b'data: ' + json.dumps(chunk).encode() + b'\n\ndata: [DONE]\n\n')
            return
        self.send(200, {'id': 'mock', 'object': 'chat.completion', 'model': model, 'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': 'mock output'}, 'finish_reason': 'stop'}]})

    def send(self, status, value):
        data = json.dumps(value).encode()
        self.send_response(status)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


def scope(key):
    return hashlib.sha256(('cli-proxy-api:caller-scope:v1\0' + key).encode()).hexdigest()


def free_port():
    with contextlib.closing(socket.socket()) as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


def run(tmp, mock):
    port = free_port()
    origin = f'http://127.0.0.1:{port}'
    plugins = tmp / 'plugins' / platform
    if not native_host:
        assert platform == 'linux/amd64', 'Use CPA_TEST_HOST for other platforms.'
    config_root = tmp.as_posix() if native_host else '/test'
    process = None
    logs_path = tmp / 'cpa.log'
    plugins.mkdir(parents=True)
    if not store_url:
        shutil.copy2(artifact, plugins / artifact.name)
    (tmp / 'auths').mkdir()
    clients = ('allowed', 'other', 'default', 'empty', 'mixed', 'child')
    keys = {label: secrets.token_hex(20) for label in (*clients, 'invalid', 'management')}
    config = {'config-version': 8, 'server': {'host': '127.0.0.1', 'port': port},
              'oauth': {'auth-dir': config_root + '/auths'}, 'management': {'secret-key': keys['management'], 'disable-control-panel': True},
              'routing': {'retry': {'request-retry': 0}, 'cooldown': {'disable-cooling': True}},
              'access': {'api-keys': [keys[k] for k in clients]},
              'api-keys': {'openai-compatibility': [{'name': 'mock-provider', 'base-url': f'http://127.0.0.1:{mock.server_port}/v1',
                            'keys': [{'api-key': 'mock-upstream'}], 'models': [{'name': m, 'alias': m} for m in ('primary','fallback','cut','bad','shared','alternate')]},
                            {'name': 'backup-provider', 'base-url': f'http://127.0.0.1:{mock.server_port}/backup/v1', 'keys': [{'api-key':'mock-backup'}], 'models': [{'name':'shared','alias':'shared'}]}]},
              'plugins': {'enabled': True, 'dir': config_root + '/plugins', 'configs': {'cpa-combo-access': {'enabled': True, 'state_file': config_root + '/plugins/data/settings.json', 'reserved_aliases': ['Legacy.Alias']}}}}
    if store_url:
        if store_url != 'official':
            config['plugins']['store-sources'] = [store_url]
        config['plugins']['configs'] = {}
    (tmp / 'config.yaml').write_text(json.dumps(config))

    def request(path, key=None, data=None, method=None, headers=None, timeout=12, wait_for_continue=False):
        headers = {'Content-Type': 'application/json', **(headers or {})}
        if key:
            headers['Authorization'] = 'Bearer ' + keys[key]
        body = json.dumps(data).encode() if data is not None else None
        if wait_for_continue:
            # CPA rejects bad credentials without reading the body. Offer the body but
            # don't send it before authorization, so TCP close can't mask the 401.
            headers.update({'Expect': '100-continue', 'Content-Length': str(len(body))})
            body = b''
        req = urllib.request.Request(origin + path, headers=headers, data=body, method=method)
        try:
            resp = urllib.request.urlopen(req, timeout=timeout)
        except urllib.error.HTTPError as exc:
            resp = exc
        with resp:
            raw = resp.read()
            return resp.status, json.loads(raw) if resp.headers.get('Content-Type', '').startswith('application/json') else raw

    def wait_for(path, status=200):
        for _ in range(80):
            if process and process.poll() is not None:
                raise AssertionError(f'Native CPA exited with code {process.returncode}')
            try:
                got, body = request(path, 'management')
                if got == status:
                    return body
            except (urllib.error.URLError, TimeoutError):
                pass
            time.sleep(.15)
        raise AssertionError(f'CPA did not return HTTP {status} for {path}')

    def start(settings_status=200):
        nonlocal process
        if native_host:
            with logs_path.open('ab') as log:
                process = subprocess.Popen([str(native_host), '-config', str(tmp / 'config.yaml')], cwd=tmp, stdout=log, stderr=log)
        else:
            subprocess.run(['docker', 'run', '--rm', '-d', '--name', name, '--network', 'host', '--user', f'{os.getuid()}:{os.getgid()}', '-v', f'{tmp}:/test', image, './CLIProxyAPI', '-config', '/test/config.yaml'], check=True, capture_output=True)
        if settings_status is None:
            wait_for('/healthz')
        else:
            wait_for(base + '/settings', settings_status)

    def stop():
        nonlocal process
        if process:
            process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
            process = None
        elif not native_host:
            subprocess.run(['docker', 'stop', '-t', '3', name], check=False, capture_output=True)

    def invoke(model='work-combo', key='allowed', stream=False, response=False, headers=None, fields=None):
        data = {'model': model, 'stream': stream, **(fields or {})}
        if response:
            data['input'] = 'hello'
        else:
            data['messages'] = [{'role': 'user', 'content': 'hello'}]
        return request('/v1/responses' if response else '/v1/chat/completions', key, data,
                       headers=headers, wait_for_continue=key in (None, 'invalid'))

    def save(settings, status=200):
        got, body = request(base + '/settings', 'management', settings, 'PUT')
        assert got == status, (got, body)
        return body

    def catalog(key):
        status, body = request('/v1/models', key)
        assert status == 200, (status, body)
        return {item['id'] for item in body['data']}

    try:
        state_file = tmp / 'plugins/data/settings.json'
        if store_url:
            start(settings_status=None)
            plugin_id = 'cpa-combo-access'
            store_api = '/v8/management/plugins/store'
            status, listing = request(store_api, 'management', timeout=60)
            assert status == 200, (status, listing)
            listing_entry = next(e for e in listing['plugins'] if e['id'] == plugin_id and (
                e['source_id'] == 'official' if store_url == 'official' else e['source_url'] == store_url))
            assert listing_entry['install_type'] == 'github-release' and not listing_entry['installed'], listing_entry
            install = f"{store_api}/{plugin_id}/install?source={listing_entry['source_id']}"
            assert request(install, method='POST')[0] in (401, 403)
            status, result = request(install, 'management', method='POST', timeout=90)
            version = os.environ.get('CPA_TEST_VERSION', '0.1.13')
            assert status == 200 and result['id'] == plugin_id and result['status'] == 'installed', (status, result)
            assert result['version'] == version and result['install_type'] == 'github-release', result
            expected = list(plugins.glob(f'{plugin_id}-v{version}.*'))
            assert len(expected) == 1 and expected[0].is_file()
            if os.environ.get('CPA_TEST_LIBRARY_SHA256'):
                assert hashlib.sha256(expected[0].read_bytes()).hexdigest() == os.environ['CPA_TEST_LIBRARY_SHA256']
            if result['restart_required']:
                stop(); start()
            else:
                wait_for(base + '/settings')
            states = wait_for('/v8/management/plugins')
            running = next(e for e in states['plugins'] if e['id'] == plugin_id)
            assert running['metadata']['version'] == version and running['registered'] and running['enabled'], running
            state_file = tmp / 'plugins/cpa-combo-access/settings.json'
            assert state_file.is_file()
            print(f'Native Plugin Store installed and registered GitHub release v{version}.', flush=True)
        else:
            start()
        assert request(base + '/settings')[0] in (401,403)
        assert request('/v1/models')[0] == 401
        assert b'<title>Combo Access</title>' in request(resource + '/settings')[1]
        entries = request('/v8/management/plugins', 'management')[1]['plugins']
        registered = next(p for p in entries if p['id'] == 'cpa-combo-access')
        assert registered['metadata']['name'] == 'Combo Access'
        assert any(menu['menu'] == 'Combo Access' for menu in registered['menus'])
        assert b'function selectCombo' in request(resource + '/app.js')[1]
        assert b'.grants' in request(resource + '/style.css')[1]
        catalog_options = request(base + '/models', 'management')[1]['models']
        pairs = {(n['model'], n['provider']) for n in catalog_options}
        assert pairs >= {('primary', 'openai-compatible-mock-provider'), ('fallback', 'openai-compatible-mock-provider'),
                         ('shared', 'openai-compatible-mock-provider'), ('shared', 'openai-compatible-backup-provider')}, pairs
        assert len(pairs) == len(catalog_options)
        cid = '1' * 32
        settings = {'version': 1, 'revision': 0, 'combos': [{'id': cid, 'name': 'work-combo', 'enabled': True, 'models': ['primary','fallback']}],
                    'keys': {scope(keys['allowed']): {'combos': [cid], 'direct_models': []}, scope(keys['other']): {'combos': [], 'direct_models': ['fallback']}}}
        s = save(settings)
        assert catalog('allowed') == {'work-combo'}, catalog('allowed')
        assert catalog('other') == {'fallback'}
        assert catalog('default') >= {'primary','fallback'} and 'work-combo' not in catalog('default')
        assert invoke('fallback', 'allowed')[0] == 403 and not calls
        assert invoke(key='other')[0] == 403 and not calls
        assert invoke(key='default')[0] == 403 and not calls
        assert invoke(key=None)[0] == 401 and not calls
        for response in (False, True):
            for stream in (False, True):
                calls.clear()
                status, payload = invoke(stream=stream, response=response)
                assert status == 200 and calls == ['primary','fallback'], (status,payload,calls,response,stream)
                assert ('mock output' in json.dumps(payload)) if not stream else (b'mock output' in payload), payload
        print('OpenAI Chat and Responses: alias-only access, denied requests, model catalog, and streaming/non-streaming 429 fallback passed.', flush=True)
        save({**s, 'combos': [{**s['combos'][0], 'models': []}]}, 422)
        save({**s, 'combos': [{**s['combos'][0], 'models': ['fallbak']}]}, 422)
        save({**s, 'combos': [{**s['combos'][0], 'name': 'fallback'}]}, 422)
        save(settings, 409)
        assert catalog('allowed') == {'work-combo'} and invoke('fallback')[0] == 403
        targets = [{'model':'shared', 'provider':f'openai-compatible-{name}'} for name in ('backup-provider', 'mock-provider')]
        save({**s, 'combos': [{**s['combos'][0], 'models': [targets[0], targets[0]]}]}, 422)
        save({**s, 'combos': [{**s['combos'][0], 'models': [{'model':'shared', 'provider':'unknown-provider'}]}]}, 422)
        s = save({**s, 'combos': [{**s['combos'][0], 'models': targets}]})
        for stream in (False,True):
            calls.clear()
            assert invoke(stream=stream)[0] == 200 and calls == ['shared','shared'], (stream,calls)
        print('Same model on two providers: distinct catalog options, explicit routing, and provider fallback passed.', flush=True)
        s = save({**s, 'combos': [{**s['combos'][0], 'models': ['cut','fallback']}]})
        calls.clear()
        status, payload = invoke(stream=True)
        assert status == 200 and b'mock output' in payload and calls == ['cut'], (status,payload,calls)
        s = save({**s, 'combos': [{**s['combos'][0], 'models': ['bad','fallback']}]})
        calls.clear()
        status, payload = invoke()
        assert status == 400 and calls == ['bad'], (status,payload,calls)
        s = save({**s, 'combos': [{**s['combos'][0], 'models': ['primary']}]})
        assert invoke()[0] == 429, invoke()
        original = s['combos'][0]
        alias = 'Opus_Fallback.v2'
        mixed_case = {**original, 'name': alias, 'models': ['fallback', 'primary']}
        invalid_names = ['Auto', 'FallBack', 'A' * 81, '.Opus', 'Opus Work', 'Opus/Work', 'Opus:free']
        if not store_url:
            invalid_names.append('legacy.ALIAS')
        for invalid_name in invalid_names:
            save({**s, 'combos': [{**original, 'name': invalid_name}]}, 422)
        save({**s, 'combos': [mixed_case, {**mixed_case, 'id': '2'*32, 'name': alias.lower()}]}, 422)
        for conflicting_name in (alias, alias.lower()):
            bad_grants = {**s['keys'], scope(keys['other']): {'combos': [], 'direct_models': [conflicting_name]}}
            save({**s, 'combos': [mixed_case], 'keys': bad_grants}, 422)
        save({**s, 'combos': [mixed_case, {'id': '2'*32, 'name': 'upper', 'enabled': True, 'models': [alias]}]}, 422)
        assert catalog('allowed') == {'work-combo'}
        s = save({**s, 'combos': [mixed_case]})
        assert s['combos'][0]['name'] == alias and catalog('allowed') == {alias}
        assert alias not in catalog('default') and alias.lower() not in catalog('default')
        for response in (False, True):
            for stream in (False, True):
                calls.clear()
                status, body = invoke(alias, stream=stream, response=response)
                assert status == 200 and calls == ['fallback'] and 'mock output' in str(body), (status, body, calls)
            calls.clear()
            assert invoke(alias, 'other', response=response)[0] == 403
            assert invoke(alias.lower(), 'allowed', response=response)[0] == 403
            assert invoke(alias.lower(), 'default', response=response)[0] == 403 and not calls
        print('Mixed-case, dotted and underscored names, exact spelling and collision checks passed.', flush=True)
        s = save({**s, 'combos': [{**mixed_case, 'name': 'renamed-combo'}]})
        calls.clear()
        assert catalog('allowed') == {'renamed-combo'} and invoke('renamed-combo')[0] == 200 and calls == ['fallback']
        s = save({**s, 'combos': [{**s['combos'][0], 'enabled': False}]})
        assert not catalog('allowed') and invoke('renamed-combo')[0] == 403
        s = save({**s, 'combos': [{**s['combos'][0], 'enabled': True}]})
        browser = os.environ.get('CPA_TEST_BROWSER')
        if browser:
            subprocess.run([browser, origin, keys['management'], keys['allowed'], scope(keys['allowed'])], check=True, timeout=65)
            s = request(base + '/settings', 'management')[1]
            assert s['keys'][scope(keys['allowed'])] == {'combos': [cid], 'direct_models': []}
        root_combo = {**s['combos'][0], 'models': [{'combo_id': '2' * 32}, 'primary', 'fallback']}
        child = {'id': '2' * 32, 'name': 'child-combo', 'enabled': True, 'models': [{'combo_id': '3' * 32}]}
        leaf = {'id': '3' * 32, 'name': 'leaf-combo', 'enabled': True,
                'models': ['primary', targets[0], targets[1]]}
        s = save({**s, 'combos': [root_combo, child, leaf]})
        assert catalog('allowed') == {'renamed-combo'}
        for forbidden in ('child-combo', 'leaf-combo', 'primary', 'shared'):
            calls.clear()
            assert invoke(forbidden)[0] == 403 and not calls
        for response in (False, True):
            for stream in (False, True):
                calls.clear()
                assert invoke('renamed-combo', stream=stream, response=response)[0] == 200
                assert calls == ['primary', 'shared', 'shared'], calls
        for entries in ([{'combo_id': cid}], [{'combo_id': '4' * 32}], [{'combo_id': leaf['id'], 'model': 'fallback'}]):
            save({**s, 'combos': [root_combo, {**child, 'models': entries}, leaf]}, 422)
        save({**s, 'combos': [root_combo, child]}, 422)
        leaf = {**leaf, 'name': 'renamed-leaf', 'models': ['primary', 'cut']}
        s = save({**s, 'combos': [root_combo, child, leaf]})
        calls.clear()
        status, payload = invoke('renamed-combo', stream=True)
        assert status == 200 and b'mock output' in payload and calls == ['primary', 'cut'], (status, calls)
        leaf = {**leaf, 'models': ['primary']}
        s = save({**s, 'combos': [root_combo, child, leaf]})
        calls.clear()
        assert invoke('renamed-combo')[0] == 200 and calls == ['primary', 'fallback'], calls
        root_combo = {**root_combo, 'models': [{'combo_id': child['id']}, 'fallback']}
        s = save({**s, 'combos': [root_combo, {**child, 'enabled': False}, leaf]})
        calls.clear()
        assert invoke('renamed-combo')[0] == 200 and calls == ['fallback'], calls
        s = save({**s, 'combos': [root_combo, child, leaf]})
        stop(); start()
        calls.clear()
        assert catalog('allowed') == {'renamed-combo'} and invoke('renamed-combo')[0] == 200 and calls == ['primary', 'fallback'], calls
        print('Nested combo order, permissions, cycle/dangling validation, deduplication, disable, rename, and restart passed.', flush=True)

        # Each allowed target returns output; each denied request must make zero upstream calls.
        leaf = {**leaf, 'models': ['alternate']}
        root_combo = {**root_combo, 'models': [{'combo_id': child['id']}, 'fallback']}
        disabled = {'id': '4' * 32, 'name': 'disabled-combo', 'enabled': False, 'models': ['alternate']}
        rules = {
            'allowed': {'combos': [cid, disabled['id']], 'direct_models': []},
            'other': {'combos': [], 'direct_models': ['fallback']},
            'empty': {'combos': [], 'direct_models': []},
            'mixed': {'combos': [cid], 'direct_models': ['fallback']},
            'child': {'combos': [child['id']], 'direct_models': []},
        }
        s = save({**s, 'combos': [root_combo, child, leaf, disabled],
                  'keys': {scope(keys[key]): policy for key, policy in rules.items()}})
        model_ids = {'primary', 'fallback', 'cut', 'bad', 'shared', 'alternate'}
        expected_catalogs = {'allowed': {'renamed-combo'}, 'other': {'fallback'}, 'empty': set(),
                             'mixed': {'renamed-combo', 'fallback'}, 'child': {'child-combo'}, 'default': model_ids}
        models_to_try = {'renamed-combo': 'alternate', 'child-combo': 'alternate', 'renamed-leaf': 'alternate',
                         'disabled-combo': 'alternate', 'fallback': 'fallback', 'alternate': 'alternate'}
        checked = 0
        for key, expected in expected_catalogs.items():
            assert catalog(key) == expected, (key, catalog(key), expected)
        for key in (None, 'invalid'):
            assert request('/v1/models', key)[0] == 401
        for key in (*expected_catalogs, None, 'invalid'):
            for model, upstream in models_to_try.items():
                allowed = model in expected_catalogs.get(key, ())
                expected_status = 200 if allowed else (401 if key in (None, 'invalid') else 403)
                for response in (False, True):
                    for stream in (False, True):
                        calls.clear()
                        status, body = invoke(model, key, stream, response)
                        assert status == expected_status and calls == ([upstream] if allowed else []), (key, model, response, stream, status, calls, body)
                        if allowed:
                            assert (b'mock output' in body if stream else 'mock output' in json.dumps(body)), (key, model, response, stream, body)
                        checked += 1
        forged = scope(keys['allowed'])
        for response in (False, True):
            for stream in (False, True):
                calls.clear()
                status, body = invoke('renamed-combo', 'empty', stream, response,
                                      headers={'Caller-Scope': forged, 'X-Caller-Scope': forged},
                                      fields={'caller_scope': forged, 'metadata': {'caller_scope': forged}})
                assert status == 403 and not calls, (status, body, calls)
        # Replace and remove a saved policy. Revokes apply without restart; removal restores only the default.
        updated = {**s['keys'], scope(keys['mixed']): rules['empty']}
        s = save({**s, 'keys': updated})
        calls.clear()
        assert not catalog('mixed') and invoke('renamed-combo', 'mixed')[0] == 403 and invoke('fallback', 'mixed')[0] == 403 and not calls
        s = save({**s, 'keys': {scope_id: policy for scope_id, policy in updated.items() if scope_id != scope(keys['mixed'])}})
        assert catalog('mixed') == model_ids and invoke('renamed-combo', 'mixed')[0] == 403 and not calls
        assert invoke('fallback', 'mixed')[0] == 200 and calls == ['fallback']
        for key in (*clients, None, 'invalid'):
            assert request(base + '/settings', key)[0] in (401, 403)
            assert request(base + '/models', key)[0] in (401, 403)
        print(f'Access matrix: {checked} inference cases across 8 credentials and 4 route/mode pairs; catalogs, identity isolation, live policy changes, and management access passed.', flush=True)
        print('Invalid saves, stale writes, no fallback after streaming starts, rename, reorder, disable, and restart persistence passed.', flush=True)
        stop()
        state_file.write_text('{bad json')
        start(settings_status=503)
        assert not catalog('allowed') and invoke('fallback')[0] == 403
        print('Corrupt settings at startup: plugin stays loaded and access fails closed.', flush=True)
    except Exception:
        if native_host:
            log_text = logs_path.read_text(errors='replace') if logs_path.exists() else ''
        else:
            logs = subprocess.run(['docker', 'logs', name], capture_output=True, text=True, check=False)
            log_text = logs.stdout + logs.stderr
        lines = log_text.splitlines()
        print('\n'.join(lines if len(lines) <= 115 else [*lines[:80], '…', *lines[-35:]]), flush=True)
        raise
    finally:
        stop()


if __name__ == '__main__':
    with tempfile.TemporaryDirectory(prefix='cpa-access-test-') as tmp, http.server.ThreadingHTTPServer(('127.0.0.1', 0), Mock) as mock:
        threading.Thread(target=mock.serve_forever, daemon=True).start()
        try:
            run(pathlib.Path(tmp), mock)
        finally:
            mock.shutdown()
