#!/usr/bin/env python3
"""Exercise the release artifact with mock models in Docker or a native CPA process."""
import contextlib
import hashlib
import http.server
import json
import os
import pathlib
import re
import secrets
import shutil
import socket
import ssl
import subprocess
import tempfile
import threading
import time
import urllib.request
import urllib.error

root = pathlib.Path(__file__).resolve().parents[1]
image = os.environ.get('CPA_TEST_IMAGE', 'eceasy/cli-proxy-api@sha256:29717a242f16aa12256b36a2d86f5ac7bbfe2dd002f23ce66eeb27fddbc096c0')
plugin_version = (root / 'plugin.go').read_text().split('const version = "', 1)[1].split('"', 1)[0]
artifact = pathlib.Path(os.environ.get('CPA_TEST_ARTIFACT', root / f'dist/cpa-combo-access-v{plugin_version}.so'))
name = 'cpa-combo-test-' + secrets.token_hex(5)
calls = []
mock_models = ('primary', 'fallback', 'cut', 'early-cut', 'blank', 'filtered', 'policy-error', 'slow-open',
               'bad', 'billing', 'quota-403', 'balance-403', 'permission-403', 'bare-403', 'policy-403', 'billing-open', 'billing-cut', 'retry-once', 'retry-always', 'shared', 'alternate')
codex_models = ('mock-codex-large', 'mock-codex-terminal', 'mock-codex-split', 'mock-codex-metadata', 'mock-codex-empty')
codex_failure_models = {'mock-codex-cut': 'missing_completion', 'mock-codex-failed': 'provider_error'}
codex_before_output = 'mock-codex-before-output'
billing_error = {'error': {'message': 'Add credits at https://billing.example.test/private',
                           'type': 'insufficient_funds'}}
base = '/v0/management/plugins/cpa-combo-access'
resource = '/v0/resource/plugins/cpa-combo-access'
native_host = os.environ.get('CPA_TEST_HOST')
platform = os.environ.get('CPA_TEST_PLATFORM', 'linux/amd64')
store_url = os.environ.get('CPA_TEST_STORE_URL')
quota_router = os.environ.get('CPA_TEST_QUOTA_ROUTER')
routing_model = 'gpt-6-luna'
quota_token = 'synthetic-quota-router-token'
if native_host:
    native_host = pathlib.Path(native_host).resolve(strict=True)
    assert store_url or 'CPA_TEST_ARTIFACT' in os.environ, 'Set CPA_TEST_ARTIFACT for a native test.'


class Mock(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        assert self.path == '/backend-api/wham/usage' and self.headers.get('Authorization') == 'Bearer ' + quota_token
        self.send(200, {'plan_type': 'plus', 'rate_limit': {
            'allowed': True, 'limit_reached': False,
            'primary_window': {'used_percent': 20, 'limit_window_seconds': 18000, 'reset_at': int(time.time()) + 900},
            'secondary_window': {'used_percent': 10, 'limit_window_seconds': 604800, 'reset_at': int(time.time()) + 86400},
        }})

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['content-length'])))
        model = body['model']
        calls.append(model)
        if quota_router and model == routing_model:
            assert self.headers.get('Authorization') == 'Bearer ' + quota_token
            return self.send_codex('mock-codex-empty' if 'fixture-empty' in json.dumps(body) else model)
        if model in codex_models or model in codex_failure_models or model == codex_before_output:
            return self.send_codex(model)
        if model == 'primary' or (model == 'shared' and self.path.startswith('/backup/')):
            return self.send(429, {'error': {'message': 'rate limit', 'type': 'rate_limit_error'}})
        if model == 'bad':
            return self.send(400, {'error': {'message': 'invalid request', 'type': 'invalid_request_error'}})
        if model == 'billing':
            return self.send(402, billing_error)
        if model == 'bare-403':
            return self.send(403, 'synthetic private denial')
        if model in ('quota-403', 'balance-403', 'permission-403', 'policy-403'):
            code, kind = {
                'quota-403': ('insufficient_quota', 'permission_error'),
                'balance-403': ('', 'AUTHZ_INSUFFICIENT_BALANCE'),
                'permission-403': ('permission_denied', 'permission_error'),
                'policy-403': ('insufficient_quota', 'content_policy_violation'),
            }[model]
            return self.send(403, {'error': {'code': code, 'type': kind, 'message': 'synthetic private denial'}})
        if model == 'retry-always' or (model == 'retry-once' and calls.count(model) == 1):
            return self.send(503, {'error': {'type': 'service_unavailable', 'message': 'private-upstream-retry-marker'}})
        usage = {'prompt_tokens': 31, 'completion_tokens': 9, 'total_tokens': 40,
                 'prompt_tokens_details': {'cached_tokens': 12}, 'completion_tokens_details': {'reasoning_tokens': 5}}
        if body.get('stream'):
            self.send_response(200)
            self.send_header('Content-Type', 'text/event-stream')
            self.end_headers()
            def frame(data):
                self.wfile.write(b'data: ' + json.dumps(data).encode() + b'\n\n')
                self.wfile.flush()

            opening_only = model in ('early-cut', 'blank', 'filtered', 'policy-error', 'slow-open', 'billing-open')
            delta = {'role': 'assistant'}
            if not opening_only:
                delta['content'] = 'mock output'
            chunk = {'id': f'mock-{model}', 'object': 'chat.completion.chunk', 'created': 1, 'model': model, 'choices': [{'index': 0, 'delta': delta, 'finish_reason': None}]}
            frame(chunk)
            if model in ('cut', 'early-cut'):
                time.sleep(.15)
                frame({'error': {'message': 'upstream unavailable', 'type': 'server_error', 'code': 'unavailable'}})
            elif model in ('billing-open', 'billing-cut'):
                time.sleep(.15)
                frame(billing_error)
            elif model == 'policy-error':
                frame({'error': {'message': 'blocked', 'type': 'server_error', 'code': 'content_policy_violation'}})
            elif model == 'slow-open':
                time.sleep(22)
            else:
                reason = 'content_filter' if model == 'filtered' else 'stop'
                chunk['choices'] = [{'index': 0, 'delta': {}, 'finish_reason': reason}]
                frame(chunk)
                frame({**chunk, 'choices': [], 'usage': usage})
                self.wfile.write(b'data: [DONE]\n\n')
            return
        self.send(200, {'id': 'mock', 'object': 'chat.completion', 'usage': usage, 'model': model, 'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': 'mock output'}, 'finish_reason': 'stop'}]})

    def send_codex(self, model):
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream')
        self.end_headers()

        def frame(event):
            self.wfile.write(b'event: ' + event['type'].encode() + b'\ndata: ' + json.dumps(event).encode() + b'\n\n')

        response = {'id': 'resp_mock', 'model': model, 'object': 'response', 'created_at': 1730000000,
                    'status': 'in_progress', 'output': []}
        if model == 'mock-codex-large':
            response['instructions'] = 'x' * 72_000
        frame({'type': 'response.created', 'response': response})
        if model == 'mock-codex-metadata':
            frame({'type': 'response.metadata', 'metadata': {}})
        if model not in ('mock-codex-terminal', 'mock-codex-empty', codex_before_output):
            frame({'type': 'response.output_item.added', 'output_index': 0,
                   'item': {'id': 'msg_mock', 'type': 'message', 'role': 'assistant',
                            'status': 'in_progress', 'content': []}})
            frame({'type': 'response.content_part.added', 'item_id': 'msg_mock',
                   'output_index': 0, 'content_index': 0,
                   'part': {'type': 'output_text', 'text': '', 'annotations': []}})
            delta = {'type': 'response.output_text.delta', 'item_id': 'msg_mock', 'output_index': 0,
                     'content_index': 0, 'delta': 'codex fixture answer'}
            if model == 'mock-codex-split':
                first, last = json.dumps(delta).split('"delta":', 1)
                self.wfile.write(b'event: response.output_text.delta\ndata: ' + first.encode()
                                 + b'\ndata: "delta":' + last.encode() + b'\n\n')
            else:
                frame(delta)
        if model in codex_failure_models or model == codex_before_output:
            if model == 'mock-codex-failed':
                response.update(status='failed', error={'code': 'invalid_prompt', 'message': 'private-codex-failure-marker'})
                frame({'type': 'response.failed', 'response': response})
            return
        message = {'type': 'message', 'id': 'msg_mock', 'role': 'assistant', 'status': 'completed',
                   'content': [{'type': 'output_text', 'text': 'codex fixture answer', 'annotations': []}]}
        response.pop('instructions', None)
        response.update(status='completed', output=[] if model == 'mock-codex-empty' else [message],
                        usage={'input_tokens': 1, 'output_tokens': 3, 'total_tokens': 4})
        frame({'type': 'response.completed', 'response': response})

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


class CodexProxy(http.server.BaseHTTPRequestHandler):
    def do_CONNECT(self):
        # Terminate TLS locally. Never dial the requested host or forward traffic.
        if self.path != 'chatgpt.com:443':
            self.send_error(502)
            return
        self.send_response(200)
        self.end_headers()
        with self.server.tls.wrap_socket(self.connection, server_side=True) as conn:
            Mock(conn, self.client_address, self.server)


def configure_quota_fixture(tmp, config, plugins):
    assert native_host and not store_url, 'CPA_TEST_QUOTA_ROUTER requires native CPA and local libraries'
    shutil.copy2(quota_router, plugins / pathlib.Path(quota_router).name)
    config['plugins']['configs']['quota-first-router'] = {'enabled': True, 'priority': 100}
    config['observability'] = {'usage': {'usage-statistics-enabled': True}}
    config['oauth']['excluded-models'] = {'codex': [*codex_models, *codex_failure_models, codex_before_output]}
    cert, key = tmp / 'fixture.pem', tmp / 'fixture.key'
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                    '-subj', '/CN=chatgpt.com', '-addext', 'subjectAltName=DNS:chatgpt.com',
                    '-keyout', str(key), '-out', str(cert)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
    proxy = http.server.ThreadingHTTPServer(('127.0.0.1', 0), CodexProxy)
    proxy.tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    proxy.tls.load_cert_chain(cert, key)
    env = {k: v for k, v in os.environ.items() if not k.lower().endswith('_proxy')}
    loopback_proxy = f'http://127.0.0.1:{proxy.server_port}'
    (tmp / 'auths' / 'fixture-account.json').write_text(json.dumps({
        'type': 'codex', 'access_token': quota_token, 'account_id': 'fixture-account', 'proxy_url': loopback_proxy,
        'email': 'fixture@example.invalid', 'expired': '2099-01-01T00:00:00Z',
    }))
    env.update(HTTPS_PROXY=loopback_proxy, HTTP_PROXY=loopback_proxy, SSL_CERT_FILE=str(cert))
    threading.Thread(target=proxy.serve_forever, daemon=True).start()
    return proxy, env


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
                            'keys': [{'api-key': 'mock-upstream'}], 'models': [{'name': m, 'alias': m} for m in mock_models]},
                            {'name': 'backup-provider', 'base-url': f'http://127.0.0.1:{mock.server_port}/backup/v1', 'keys': [{'api-key':'mock-backup'}], 'models': [{'name':'shared','alias':'shared'}]}],
                           'codex': [{'name': 'mock-codex', 'base-url': f'http://127.0.0.1:{mock.server_port}',
                                      'keys': [{'api-key': 'mock-codex-credential'}],
                                      'models': [{'name': m, 'alias': m} for m in (*codex_models, *codex_failure_models, codex_before_output)]}]},
              'plugins': {'enabled': True, 'dir': config_root + '/plugins', 'configs': {'cpa-combo-access': {'enabled': True, 'state_file': config_root + '/plugins/data/settings.json', 'reserved_aliases': ['Legacy.Alias']}}}}
    if store_url:
        if store_url != 'official':
            config['plugins']['store-sources'] = [store_url]
        config['plugins']['configs'] = {}
    proxy, process_env = configure_quota_fixture(tmp, config, plugins) if quota_router else (None, None)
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

    def read_logs():
        if native_host:
            return logs_path.read_text(errors='replace') if logs_path.exists() else ''
        logs = subprocess.run(['docker', 'logs', name], capture_output=True, text=True, check=False)
        return logs.stdout + logs.stderr

    def start(settings_status=200):
        nonlocal process
        if native_host:
            with logs_path.open('ab') as log:
                process = subprocess.Popen([str(native_host), '-config', str(tmp / 'config.yaml')], cwd=tmp, stdout=log, stderr=log, env=process_env)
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

    def invoke(model='work-combo', key='allowed', stream=False, response=False, headers=None, fields=None, timeout=12):
        data = {'model': model, 'stream': stream}
        if response:
            data['input'] = 'hello'
        else:
            data['messages'] = [{'role': 'user', 'content': 'hello'}]
        return request('/v1/responses' if response else '/v1/chat/completions', key, {**data, **(fields or {})},
                       headers=headers, timeout=timeout, wait_for_continue=key in (None, 'invalid'))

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
            version = os.environ.get('CPA_TEST_VERSION', plugin_version)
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
        assert request(base + '/backup-health')[0] in (401,403)
        assert request(resource + '/backup-health')[0] == 404
        assert request(base + '/backup-health', 'management') == (200, {'sign_in_required': {}})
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
        for order, expected in ((['primary', 'billing', 'fallback'], 200), (['primary', 'billing'], 402),
                                (['billing', 'bad', 'fallback'], 400)):
            s = save({**s, 'combos': [{**s['combos'][0], 'models': order}]})
            for response in (False, True):
                for stream in (False, True):
                    calls.clear()
                    status, payload = invoke(response=response, stream=stream)
                    assert status == expected and calls == (order[:2] if expected == 400 else order), (response, stream, status, payload, calls)
                    if expected == 200:
                        assert 'mock output' in str(payload), payload
                    if expected == 402:
                        assert 'upstream provider requires payment or more credits' in str(payload), payload
                    assert 'billing.example.test' not in str(payload), payload
        for model in ('quota-403', 'balance-403', 'permission-403', 'bare-403', 'policy-403'):
            order = ['primary', model, 'fallback']
            s = save({**s, 'combos': [{**s['combos'][0], 'models': order}]})
            for response in (False, True):
                for stream in (False, True):
                    calls.clear()
                    status, payload = invoke(response=response, stream=stream)
                    expected = 200 if model in ('quota-403', 'balance-403') else 403
                    assert status == expected and calls == (order if expected == 200 else order[:2]), (model, response, stream, status, payload, calls)
                    assert 'synthetic private denial' not in str(payload), payload
                    if expected == 200:
                        assert 'mock output' in str(payload), payload
        s = save({**s, 'combos': [{**s['combos'][0], 'models': ['primary', 'quota-403']}]})
        for response in (False, True):
            for stream in (False, True):
                calls.clear()
                status, payload = invoke(response=response, stream=stream)
                assert status == 402 and calls == ['primary', 'quota-403'], (response, stream, status, payload, calls)
                assert 'upstream provider requires payment or more credits' in str(payload) and 'synthetic private denial' not in str(payload), payload
        quota_logs = [line for line in read_logs().splitlines() if 'combo-access: ' in line]
        classified = [json.loads('{' + line.split(' {', 1)[1]) for line in quota_logs if '"quota_403":' in line]
        for model, verdict, routed_status, expected_count in (
            ('quota-403', 'confirmed_quota', 402, 8), ('balance-403', 'confirmed_quota', 402, 4),
            ('bare-403', 'no_usable_code', 403, 4), ('permission-403', 'unrecognized_code', 403, 4),
            ('policy-403', 'conflicting_code', 403, 4),
        ):
            rows = [row for row in classified if row['model'] == model]
            assert len(rows) == expected_count and all((row['upstream_status'], row['status'], row['quota_403']) == (403, routed_status, verdict) for row in rows), rows
        assert len(classified) == 24
        assert all(not any(secret in line for secret in ('synthetic private denial', 'permission_denied', 'insufficient_quota', 'AUTHZ_INSUFFICIENT_BALANCE', 'content_policy_violation')) for line in quota_logs)
        print('Native host quota 403: routing unchanged; safe classification logged for each outcome.', flush=True)
        for response in (False, True):
            for first in ('billing-open', 'billing-cut'):
                s = save({**s, 'combos': [{**s['combos'][0], 'models': [first, 'fallback']}]})
                calls.clear()
                status, payload = invoke(response=response, stream=True)
                assert status == 200 and b'mock output' in payload, (response, status, payload, calls)
                if first == 'billing-open':
                    assert calls == [first, 'fallback'] and b'mock-billing-open' not in payload, (response, payload, calls)
                else:
                    assert calls == [first] and b'No further fallback was attempted.' in payload, (response, payload, calls)
                assert b'billing.example.test' not in payload, payload
        print('HTTP 402 and structured billing errors: ordered fallback, safe final error, and no mid-answer switch passed.', flush=True)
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
        for response in (False, True):
            for first in ('early-cut', 'blank'):
                s = save({**s, 'combos': [{**s['combos'][0], 'models': [first, 'fallback']}]})
                calls.clear()
                status, payload = invoke(stream=True, response=response)
                expected = [first, first, 'fallback'] if first == 'early-cut' else [first, 'fallback']
                assert status == 200 and b'mock output' in payload and calls == expected, (response, status, payload, calls)
                assert f'mock-{first}'.encode() not in payload, payload
            s = save({**s, 'combos': [{**s['combos'][0], 'models': ['cut', 'fallback']}]})
            calls.clear()
            status, payload = invoke(stream=True, response=response)
            assert status == 200 and b'mock output' in payload and calls == ['cut'], (response, status, payload, calls)
            assert b'No further fallback was attempted.' in payload, payload
            s = save({**s, 'combos': [{**s['combos'][0], 'models': ['policy-error', 'fallback']}]})
            calls.clear()
            status, payload = invoke(stream=True, response=response)
            assert status == 400 and calls == ['policy-error'], (response, status, payload, calls)
        s = save({**s, 'combos': [{**s['combos'][0], 'models': ['filtered', 'fallback']}]})
        calls.clear()
        status, payload = invoke(stream=True)
        assert status == 200 and b'content_filter' in payload and calls == ['filtered'], (status, payload, calls)
        s = save({**s, 'combos': [{**s['combos'][0], 'models': ['slow-open', 'fallback']}]})
        calls.clear()
        status, payload = invoke(stream=True, timeout=20)
        assert status == 200 and b'mock output' in payload and calls == ['slow-open', 'fallback'], (status, payload, calls)
        assert b'mock-slow-open' not in payload, payload
        print('Opening errors, empty streams, startup timeout, explicit safety stops, and no mid-answer switch passed.', flush=True)
        if quota_router:
            for _ in range(60):
                status, quota = request('/v0/management/plugins/quota-first-router/monitor', 'management')
                if status == 200 and quota.get('fresh_accounts') == 1:
                    break
                time.sleep(.1)
            else:
                raise AssertionError('mock quota not ready')
            target = {'model': routing_model, 'provider': 'codex'}
            s = save({**s, 'combos': [{**s['combos'][0], 'models': [target, 'fallback']}]})
            check_quota_correlation(invoke, read_logs, keys)
        for first in codex_models:
            target = {'model': first, 'provider': 'codex'}
            s = save({**s, 'combos': [{**s['combos'][0], 'models': [target, 'fallback']}]})
            for response in (False, True):
                # Native CPA Chat may not output text when Codex only sends it in response.completed.
                if not response and first == 'mock-codex-terminal':
                    continue
                calls.clear()
                status, direct = invoke(first, 'default', stream=True, response=response)
                assert status == 200 and calls == [first], (first, response, status, direct, calls)
                calls.clear()
                status, combo = invoke(stream=True, response=response)
                expected = [first, 'fallback'] if first == 'mock-codex-empty' else [first]
                assert status == 200 and calls == expected, (first, response, status, combo[:1000], calls)
                if first == 'mock-codex-empty':
                    assert b'codex fixture answer' not in direct and b'mock output' in combo
                else:
                    assert b'codex fixture answer' in direct and b'codex fixture answer' in combo
        print('Native Codex: large metadata, terminal-only output, metadata, multiline SSE, and real emptiness passed.', flush=True)
        s = save({**s, 'combos': [{**s['combos'][0], 'models': [{'model': codex_before_output, 'provider': 'codex'}, 'fallback']}]})
        for response in (False, True):
            calls.clear()
            status, payload = invoke(stream=True, response=response)
            assert status == 200 and calls == [codex_before_output, 'fallback'] and b'mock output' in payload, (response, status, calls, payload)
        for first, kind in codex_failure_models.items():
            s = save({**s, 'combos': [{**s['combos'][0], 'models': [{'model': first, 'provider': 'codex'}, 'fallback']}]})
            for response in (False, True):
                calls.clear()
                status, payload = invoke(stream=True, response=response)
                assert status == 200 and calls == [first], (first, response, status, calls)
                assert b'codex fixture answer' in payload and b'No further fallback was attempted.' in payload, (first, response, payload)
                assert b'private-codex-failure-marker' not in payload
            prefix = 'combo-access: request summary '
            summaries = [json.loads(line.split(prefix, 1)[1]) for line in read_logs().splitlines() if prefix in line]
            matches = [row for row in summaries if row['model'] == first]
            assert len(matches) == 2 and all(row['stream_failure'] == kind and row['outcome'] == 'failed_after_commit' and row['status'] == 502 for row in matches), matches
            assert not any('private-codex-failure-marker' in str(row) for row in matches)
        print('Native Codex: missing completion and provider errors logged separately; no retry after output.', flush=True)
        for first, order in (('retry-once', ['retry-once', 'retry-once']),
                             ('retry-always', ['retry-always', 'retry-always', 'fallback'])):
            s = save({**s, 'combos': [{**s['combos'][0], 'models': [first, 'fallback']}]})
            for response in (False, True):
                calls.clear()
                status, payload = invoke(stream=True, response=response)
                assert status == 200 and b'mock output' in payload and calls == order, (response, status, payload, calls)
            calls.clear()
            assert invoke()[0] == 200 and calls == [first, 'fallback'], calls
        log_prefix = 'combo-access: candidate routing '
        routing_logs = [line for line in read_logs().splitlines() if log_prefix in line]
        assert all(re.search(r'\] \[([0-9a-f]{8})\] ', line) for line in routing_logs), routing_logs
        routing_events = [json.loads(line.split(log_prefix, 1)[1]) for line in routing_logs]
        for action, model, reason, status in (
            # CPA preserves the Chat 503 and can normalize the Responses failure to 502.
            ('retry', 'retry-once', 'upstream_error', 502),
            ('fallback', 'retry-always', 'upstream_error', 502),
            ('fallback', 'primary', 'rate_limited', 429),
            ('fallback', 'billing', 'payment_required', 402),
            ('fallback', 'blank', 'empty_stream', 502),
            ('fallback', 'slow-open', 'combo_startup_timeout', 504),
        ):
            fields = dict(action=action, model=model, reason=reason, status=status, combo='work-combo')
            matches = [event for event in routing_events if fields.items() <= event.items()]
            assert matches and all(event['elapsed_ms'] >= 0 and event['provider'] for event in matches), (fields, routing_events)
        assert all('private-upstream-retry-marker' not in line and 'billing.example.test' not in line for line in routing_logs)
        assert any(e['model'] == 'slow-open' and e['reason'] == 'combo_startup_timeout' and e['stage'] == 'await_output'
                   and e['opening_chunks'] > 0 for e in routing_events)
        summary_prefix = 'combo-access: request summary '
        summaries = [json.loads(line.split(summary_prefix, 1)[1]) for line in read_logs().splitlines() if summary_prefix in line]
        assert any(e['model'] == 'cut' and e['outcome'] == 'failed_after_commit' and e['first_output_ms'] >= 0 for e in summaries)
        assert any(e['model'] == 'mock-codex-large' and e.get('commit') == 'inspection_limit' and 'first_output_ms' not in e for e in summaries)
        print('Bounded retries, unchanged non-streaming fallback, and safe routing and summary logs passed.', flush=True)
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
            result = save({**s, 'combos': [{**original, 'name': invalid_name}]}, 422)
            if invalid_name == 'FallBack':
                assert 'registered in CPA as model "fallback" by mock-provider' in result['error'], result
            if invalid_name == 'legacy.ALIAS':
                assert 'reserved for another router' in result['error'], result
        result = save({**s, 'combos': [mixed_case, {**mixed_case, 'id': '2'*32, 'name': alias.lower()}]}, 422)
        assert f'A Combo Access combo named "{alias}" already exists' in result['error'], result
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
        order = [leaf, root_combo, child]
        reordered = save({**s, 'combos': order})
        assert reordered['combos'] == order and reordered['keys'] == s['keys']
        save({**s, 'combos': order}, 409)
        stop(); start()
        s = request(base + '/settings', 'management')[1]
        assert s == reordered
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
        model_ids = set(mock_models) | set(codex_models) | set(codex_failure_models) | {codex_before_output}
        if quota_router:
            fixture_models = {m['model'] for m in request(base + '/models', 'management')[1]['models']
                              if m['provider'] == 'codex'}
            assert routing_model in fixture_models
            model_ids |= fixture_models
        expected_catalogs = {'allowed': {'renamed-combo'}, 'other': {'fallback'}, 'empty': set(),
                             'mixed': {'renamed-combo', 'fallback'}, 'child': {'child-combo'}, 'default': model_ids}
        # A single allowance covers the public combo and direct calls, not a
        # second charge for the alias or cached/reasoning token subsets.
        limited = scope(keys['mixed'])
        usage_path = base + '/usage?scope=' + limited
        reset_path = base + '/usage/reset'
        limit = {'tokens': 320, 'period': 'daily'}
        s = save({**s, 'limits': {limited: limit}})
        targets_to_meter = [('fallback', 'fallback'), ('renamed-combo', 'alternate')]
        for blocked in (False, True):
            for response in (False, True):
                for stream in (False, True):
                    for model, upstream in targets_to_meter:
                        calls.clear()
                        status, body = invoke(model, 'mixed', stream, response)
                        if blocked:
                            assert status == 429 and 'quota_exceeded' in str(body) and not calls, (status, body, calls)
                        else:
                            assert status == 200 and calls == [upstream], (status, calls)
            if not blocked:
                for _ in range(80):
                    usage = request(usage_path, 'management')[1]
                    if usage.get('used') == 320:
                        break
                    time.sleep(.05)
                assert usage['used'] == 320 and usage['reset_at'].endswith('T00:00:00Z'), usage
                assert request(base + '/usage-summary', 'management') == (200, {'revision': s['revision'], 'usage': {limited: usage}})
                save({**s, 'limits': {limited: {**limit, 'tokens': 0}}}, 422)
                stop(); start()
                assert request(usage_path, 'management') == (200, usage)
        assert invoke('alternate', 'mixed')[0] == 403 and not calls
        assert catalog('mixed') == expected_catalogs['mixed']
        assert invoke('fallback', 'other')[0] == 200 and calls == ['fallback']
        reset = {'scope': limited, 'revision': s['revision']}
        assert request(reset_path, 'management', {**reset, 'revision': 0}, 'PUT')[0] == 409
        assert request(usage_path, 'management')[1]['used'] == 320
        assert request(reset_path, 'management', reset, 'PUT')[1]['used'] == 0
        assert invoke('fallback', 'mixed')[0] == 200
        s = save({**s, 'limits': {}})
        print('Shared token allowance, access-first denials, restart, reset and key isolation passed.', flush=True)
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
        print(f'Access matrix: {checked} inference cases across 8 credentials and 4 route/mode pairs; catalogs, identity isolation and live policy changes passed.', flush=True)
        print('Invalid saves, stale writes, no fallback after streaming starts, rename, reorder, disable, and restart persistence passed.', flush=True)
        # Change a provider without re-saving combos or restarting CPA. The same
        # model is still registered on another provider and must not satisfy a pin.
        compat = '/v0/management/openai-compatibility'
        pair = {'model': 'shared', 'provider': 'openai-compatible-backup-provider'}
        leaf = {**leaf, 'models': [pair]}
        root_combo = {**root_combo, 'models': [{'combo_id': child['id']}, 'alternate']}
        dead_combo = {'id': '5' * 32, 'name': 'pinned-only', 'enabled': True, 'models': [pair]}
        auto_combo = {'id': '6' * 32, 'name': 'auto-shared', 'enabled': True, 'models': ['shared']}
        retry_combo = {'id': '7' * 32, 'name': 'retry-with-backup', 'enabled': True, 'models': ['retry-always', pair]}
        allowed_scope = scope(keys['allowed'])
        grants = {**s['keys'], allowed_scope: {'combos': [cid, dead_combo['id'], auto_combo['id'], retry_combo['id']], 'direct_models': []}}
        s = save({**s, 'combos': [root_combo, child, leaf, dead_combo, auto_combo, retry_combo], 'keys': grants})
        saved = state_file.read_bytes()

        def wait_for_backup(available):
            for _ in range(80):
                status, body = request(base + '/models', 'management')
                if status == 200 and (pair in body['models']) == available:
                    return
                time.sleep(.15)
            raise AssertionError(f'Provider availability did not become {available}')

        def check_missing_backup():
            assert catalog('allowed') == {'renamed-combo', 'auto-shared', 'retry-with-backup'}
            assert not catalog('child')
            for response in (False, True):
                for stream in (False, True):
                    calls.clear()
                    assert invoke('renamed-combo', stream=stream, response=response)[0] == 200 and calls == ['alternate'], calls
                    calls.clear()
                    status, body = invoke('pinned-only', stream=stream, response=response)
                    assert status == 503 and 'This combo has no available models' in str(body) and not calls, (status, body, calls)
                    assert invoke('pinned-only', 'other', stream=stream, response=response)[0] == 403 and not calls
                    assert invoke('auto-shared', stream=stream, response=response)[0] == 200 and calls == ['shared'], calls
            calls.clear()
            # CPA can normalize an upstream 503 to 502 during stream startup.
            status, body = invoke('retry-with-backup', stream=True)
            assert status in (502, 503) and calls == ['retry-always'], (status, body, calls)
            assert state_file.read_bytes() == saved

        def check_restored_backup():
            wait_for_backup(True)
            calls.clear()
            assert invoke('renamed-combo', stream=True)[0] == 200 and calls == ['shared', 'alternate'], calls
            assert 'pinned-only' in catalog('allowed') and 'child-combo' in catalog('child')
            assert state_file.read_bytes() == saved

        check_restored_backup()
        for disabled in (True, False):
            assert request(compat, 'management', {'name': 'backup-provider', 'value': {'disabled': disabled}}, 'PATCH')[0] == 200
            if disabled:
                wait_for_backup(False)
                check_missing_backup()
            else:
                check_restored_backup()
        providers = request(compat, 'management')[1]['openai-compatibility']
        assert request(compat + '?name=backup-provider', 'management', method='DELETE')[0] == 200
        wait_for_backup(False)
        check_missing_backup()
        assert request(compat, 'management', providers, 'PUT')[0] == 200
        check_restored_backup()
        print('Disabled/deleted provider pairs are skipped in both protocols and modes, including nesting; saved order and grants recover automatically.', flush=True)
        stop()
        state_file.write_text('{bad json')
        start(settings_status=503)
        assert not catalog('allowed') and invoke('fallback')[0] == 403
        print('Corrupt settings at startup: plugin stays loaded and access fails closed.', flush=True)
        # These rejected management logins may trigger CPA's IP ban. Run them
        # last so they cannot block legitimate management calls in the suite.
        assert request(base + '/usage-summary', 'mixed')[0] in (401, 403)
        assert request(usage_path, 'mixed')[0] in (401, 403)
        assert request(reset_path, None, reset, 'PUT')[0] in (401, 403)
        for key in (*clients, None, 'invalid'):
            assert request(base + '/settings', key)[0] in (401, 403)
            assert request(base + '/models', key)[0] in (401, 403)
        print('Management endpoints reject client credentials.', flush=True)
    except Exception:
        lines = read_logs().splitlines()
        print('\n'.join(lines if len(lines) <= 115 else [*lines[:80], '…', *lines[-35:]]), flush=True)
        raise
    finally:
        stop()
        if proxy:
            proxy.shutdown()
            proxy.server_close()


def check_quota_correlation(invoke, logs, keys):
    def events(lines, prefix):
        return [(re.search(r'\] \[([0-9a-f]{8})\] ', line), json.loads(line.split(prefix, 1)[1]))
                for line in lines.splitlines() if prefix in line]

    for response, empty in ((False, False), (True, False), (True, True)):
        start = len(logs())
        fields = {'input': 'fixture-empty' if empty else 'fixture success'} if response else None
        status, body = invoke(stream=True, response=response, fields=fields)
        assert status == 200 and (b'mock output' if empty else b'codex fixture answer') in body, (status, repr(body)[:500])
        for _ in range(50):
            lines = logs()[start:]
            picks = [p for _, p in events(lines, 'quota-first-router: codex pick ') if p.get('handled') and p['model'] == routing_model]
            usages = [u for _, u in events(lines, 'quota-first-router: codex usage ') if u['model'] == routing_model]
            summaries = events(lines, 'combo-access: request summary ')
            if picks and usages and summaries:
                break
            time.sleep(.1)
        assert len(picks) == len(usages) == len(summaries) == 1, (picks, usages, summaries)
        pick, usage = picks[0], usages[0]
        request_id, summary = summaries[0]
        assert pick['selection_id'] == usage['selection_id'] and pick['account'] == usage['account'], (pick, usage)
        assert pick['trace_id'][-8:] == usage['trace_id'][-8:] == request_id[1], (pick, usage, summary)
        assert summary['outcome'] == 'ended_cleanly' and summary['commit'] == 'useful_output', summary
        assert summary['first_output_ms'] >= 0 and summary['request_first_output_ms'] >= summary['first_output_ms'], summary
        assert summary['model'] == ('fallback' if empty else routing_model) and summary['dispatches'] == (2 if empty else 1), summary
        safe_lines = '\n'.join(line for line in lines.splitlines() if 'quota-first-router: codex ' in line or 'combo-access:' in line)
        assert not any(secret in safe_lines for secret in [*keys.values(), quota_token, 'fixture-account', 'fixture@example.invalid',
                                                          'fixture-empty', 'codex fixture answer', 'private-upstream-retry-marker'])
    print('Native CPA joined handled Codex picks, actual masked accounts, and combo outcomes for Chat and Responses.', flush=True)


if __name__ == '__main__':
    with tempfile.TemporaryDirectory(prefix='cpa-access-test-') as tmp, http.server.ThreadingHTTPServer(('127.0.0.1', 0), Mock) as mock:
        threading.Thread(target=mock.serve_forever, daemon=True).start()
        try:
            run(pathlib.Path(tmp), mock)
        finally:
            mock.shutdown()
