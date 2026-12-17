"""由 integration.sh 在临时目录中调用。只依赖 Linux Docker 和 Python 标准库。"""
import base64
import hashlib
import http.client
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import subprocess
import sys
import tarfile
import time

image = sys.argv[1]
network = 'rcm-' + secrets.token_hex(6)
app, storage = network + '-app', network + '-s3'
root = Path('store/archive/ci')
latest = root / 'latest.json'
pairs = root / 'backups'
access, secret = secrets.token_hex(10), secrets.token_hex(20)
remote_id, remote_key = secrets.token_hex(10), secrets.token_hex(20)
password, master = secrets.token_hex(16), secrets.token_hex(32)
basic = 'Basic ' + base64.b64encode(f'ci:{password}'.encode()).decode()
probe = secrets.token_bytes(64)
endpoint = 'https://storage:9443'
limits = ['--network', network, '--cpus=2', '--memory=1g', '--pull=never']
started = time.monotonic()


def step(message):
    print(f'[{time.monotonic() - started:5.1f}s] {message}')


def redact(text):
    for value in (access, secret, remote_id, remote_key, password, master, basic):
        text = text.replace(value, '***')
    return text


def docker(*args, timeout=25, check=True):
    result = subprocess.run(['docker', *args], capture_output=True, text=True,
                            errors='replace', timeout=timeout)
    if check and result.returncode:
        raise RuntimeError(f'docker {args[0]} 退出 {result.returncode}: ' +
                           redact(result.stderr + result.stdout)[-1500:])
    return result.stdout.strip()


def setup():
    info = json.loads(docker('image', 'inspect', image))[0]
    step(f"{info['Os']}/{info['Architecture']} {info['Id'][:19]}")
    assert not info['Config'].get('Volumes'), '镜像声明了卷'
    # 预建两个桶。仅临时 S3 容器挂载数据，使用宿主 UID，方便核验对象和注入故障。
    Path('store/archive').mkdir(parents=True)
    Path('store/objects').mkdir()
    Path('store/objects/probe.bin').write_bytes(probe)
    Path('s3.env').write_text(f'RCLONE_AUTH_KEY="{access},{secret}","{remote_id},{remote_key}"\n')
    docker('run', '-d', '--name', storage, *limits, '--network-alias', 'storage',
           '--user', f'{os.getuid()}:{os.getgid()}', '--env-file', 's3.env',
           '-v', f'{Path.cwd()}/tls:/tls:ro', '-v', f'{Path.cwd()}/store:/store',
           '--entrypoint', '/usr/local/bin/rclone', image, 'serve', 's3', '/store',
           '--config', '/dev/null', '--addr', ':9443', '--cert', '/tls/server.crt',
           '--key', '/tls/server.key', '--dir-cache-time', '0', '--poll-interval', '0')


def launch(**changes):
    env = dict(S3_ENDPOINT=endpoint, S3_REGION='us-east-1', S3_BUCKET='archive', S3_PREFIX='ci',
               S3_FORCE_PATH_STYLE='true', S3_ACCESS_KEY_ID=access, S3_SECRET_ACCESS_KEY=secret,
               SSL_CERT_FILE='/ci-ca.crt', PORT='8179', TZ='Asia/Shanghai', BACKUP_RETENTION='3',
               BACKUP_INTERVAL='3h', RCLONE_MANAGER_USER='ci', RCLONE_MANAGER_PASS=password,
               RCLONE_MANAGER_SECRET=master)
    env.update(changes)
    Path('app.env').write_text(''.join(f'{k}={v}\n' for k, v in env.items()))
    # 给临时 S3 使用固定 hosts 解析, 避免隔离网络 DNS 影响每个短命令的耗时.
    ip = docker('inspect', '-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}', storage)
    # Docker 29 对已停止的容器可能返回 invalid IP. 故障测试此时应跳过 hosts 映射.
    hosts = ['--add-host', 'storage:' + ip] if ip and ip != 'invalid IP' else []
    docker('create', '--name', app, *limits, *hosts, '--env-file', 'app.env', image)
    docker('cp', 'ca.crt', app + ':/ci-ca.crt')
    docker('start', app)
    assert docker('inspect', '-f', '{{len .Mounts}}', app) == '0', '应用存在挂载'


def remove():
    docker('rm', '-fv', app)


def address():
    # ubuntu-24.04 宿主直接访问内部 bridge，不发布任何端口。
    return docker('inspect', '-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}', app)


def request(path, payload=None, auth=basic, expected=200):
    conn = http.client.HTTPConnection(host, 8179, timeout=10)
    headers = {'Content-Type': 'application/json'}
    if auth:
        headers['Authorization'] = auth
    try:
        body = None if payload is None else json.dumps(payload)
        conn.request('GET' if body is None else 'POST', path, body, headers)
        response = conn.getresponse()
        data = response.read()
        if response.status != expected:
            action = (payload or {}).get('command', path)
            raise RuntimeError(f'{action} HTTP {response.status}，预期 {expected}')
        return data
    finally:
        conn.close()


def invoke(command, auth=basic, **args):
    result = json.loads(request('/api/invoke', dict(command=command, args=args), auth))
    assert result['success'], command
    return result.get('data')


def ready(auth=basic, **changes):
    global host
    launch(**changes)
    host = address()
    last = '无容器 IP'
    deadline = time.monotonic() + 45
    while host and time.monotonic() < deadline:
        try:
            assert json.loads(request('/health', auth=None))['data'] == 'OK'
            # HTTP 监听可能早于业务 rclone 就绪，等待一次实际的 RC 查询。
            invoke('get_remote_types', auth)
            return
        except (OSError, http.client.HTTPException, RuntimeError) as error:
            last = error
            if docker('inspect', '-f', '{{.State.Running}}', app) != 'true':
                break
            time.sleep(.5)
    raise RuntimeError(f'应用未就绪: {last}')


def logs(name):
    result = subprocess.run(['docker', 'logs', '--tail', '45', name], stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, timeout=10)
    return redact(result.stdout.decode(errors='replace'))


def rejected(reason, outage=False, **changes):
    launch(**changes)
    ip = address()
    # 所有恢复错误都会退避，包括损坏归档。观察两次失败后用 SIGTERM 取消后续等待。
    deadline = time.monotonic() + (20 if outage else 6)
    while docker('inspect', '-f', '{{.State.Running}}', app) == 'true':
        if ip:
            try:
                with socket.create_connection((ip, 8179), timeout=.5):
                    raise AssertionError('异常启动时业务端口已开放')
            except OSError:
                pass
        if outage and logs(app).count(reason) >= 2:
            docker('stop', '-t', '8', app)
            break
        assert time.monotonic() < deadline, f'未按预期拒绝启动，期望日志包含 {reason}'
        time.sleep(.5)
    code = int(docker('wait', app))
    assert code == 1 and reason in logs(app), f'退出码 {code}，期望错误 {reason}'
    remove()


def workflow(name):
    return dict(id='wf-ci', name=name, nodes=[dict(id='start', type='manual', category='trigger',
                                                  title='CI', x=0, y=0, config={})], edges=[])


def check_business(name):
    records = invoke('list_workflows')
    assert [(w['id'], w['name']) for w in records] == [('wf-ci', name)], f'预期工作流 {name}'
    data = request('/api/stream/remote?remote=sample&path=objects/probe.bin')
    assert data == probe, '业务 Remote 读取内容不一致'


def backup(*args):
    step('manager backup ' + ' '.join(args))
    return docker('exec', app, '/usr/local/bin/manager', 'backup', *args, timeout=75)


def current():
    version = json.loads(latest.read_bytes())['current']
    assert isinstance(version, str) and version and Path(version).name == version
    return version


def check_archive(version):
    archive = pairs / (version + '.tar.gz')
    metadata = json.loads((pairs / (version + '.json')).read_bytes())
    digest = hashlib.sha256(archive.read_bytes()).hexdigest()
    assert metadata['id'] == version and metadata['size'] == archive.stat().st_size
    assert metadata['sha256'] == digest, f'{version} SHA-256 不匹配'
    with tarfile.open(archive, 'r:gz') as tar:
        files = [m.name for m in tar if m.isfile()]
        assert any(p.endswith('config/rclone.conf') for p in files), '缺少 rclone.conf'
        assert any(p.startswith('data/') or '/data/' in p for p in files), '缺少业务设置'
        for path in files:
            assert secret.encode() not in tar.extractfile(path).read(), '归档含备份密钥'
    step(f'归档 {version}, 文件 {files}, SHA-256 校验通过')


def test():
    setup()
    step('认证参数不完整应退出')
    rejected('Web 账号和密码', RCLONE_MANAGER_PASS='')
    rejected('Web 账号和密码', RCLONE_MANAGER_USER='')
    step('无认证启动，等待周期首备份')
    ready(None, RCLONE_MANAGER_USER='', RCLONE_MANAGER_PASS='', BACKUP_INTERVAL='5s', S3_PREFIX='timer')
    assert invoke('list_workflows', None) == []
    assert backup() == 'empty', '全新空实例无需归档'
    # 默认配置只有日志和锁文件, 创建首条用户配置后验证周期上传.
    invoke('create_workflow', None, workflow=workflow('timer'))
    step(docker('exec', app, 'find', '/srv/rcm', '-maxdepth', '5', '-type', 'f'))
    timer = Path('store/archive/timer/latest.json')
    for _ in range(60):
        if timer.exists():
            break
        time.sleep(.5)
    assert json.loads(timer.read_bytes())['current'], '周期备份未提交'
    remove()

    step('全新启动、Web 和认证、创建 S3 Remote 与手动工作流')
    ready()
    assert b'<html' in request('/', auth=None).lower()
    request('/api/invoke', dict(command='list_workflows', args={}), auth=None, expected=401)
    assert invoke('list_workflows') == [] and not latest.exists()
    wanted = {'Transfers': 8, 'Checkers': 16, 'BufferSize': 8388608, 'MaxBufferMemory': 268435456}
    flags = {f['FieldName']: f.get('Value') for f in invoke('get_backend_flags') if f.get('FieldName') in wanted}
    step(f'新实例 rclone 引擎参数 {flags}')
    assert flags == wanted, '引擎启动参数与默认值不符'
    invoke('create_remote', name='sample', rcloneType='s3', parameters=dict(
        provider='Other', endpoint=endpoint, region='us-east-1', force_path_style='true',
        access_key_id=remote_id, secret_access_key=remote_key))
    invoke('create_workflow', workflow=workflow('v1'))
    check_business('v1')
    result = invoke('execute_workflow', workflowId='wf-ci', dryRun=True)
    assert result['success'] and result['completedNodes'] == 1, '工作流试运行失败'
    docker('exec', app, 'test', '-s', '/srv/rcm/config/rclone.conf')
    docker('exec', app, 'test', '-d', '/srv/rcm/data')
    backup()
    versions = [current()]
    check_archive(versions[0])
    assert backup() == 'unchanged', '无变化未跳过备份'
    for name in ('v2', 'v3', 'v4'):
        step(f'变更工作流 {name}')
        invoke('update_workflow', workflow=workflow(name))
        if name == 'v4':
            step('SIGTERM 停机提交最后一次变更')
            docker('stop', '-t', '65', app, timeout=70)
            assert docker('wait', app) == '0', '停机失败'
        else:
            backup()
        versions.append(current())
        check_archive(versions[-1])
    assert len(set(versions)) == 4, '变更未产生独立版本'
    retained = versions[1:]
    expected = {v + ext for v in retained for ext in ('.json', '.tar.gz')}
    assert {p.name for p in pairs.iterdir()} == expected, '轮换未保留最近三对对象'
    assert json.loads(latest.read_bytes())['versions'] == retained[::-1], '清单轮换错误'
    remove()

    step('删除应用后无卷重建，核对最新工作流、真实对象内容和 CLI')
    ready()
    check_business('v4')
    listing = backup('list')
    assert listing.splitlines() == retained[::-1], 'CLI 列表与保留版本不符'
    assert backup('verify').splitlines() == [v + ' OK' for v in reversed(retained)]
    remove()
    step('指定已被轮换删除的 v1，禁止静默回退')
    rejected('指定恢复版本不存在或不完整', outage=True, RESTORE_VERSION=versions[0])
    step('显式回退到 v2，强制删除以免停机生成新版本')
    ready(RESTORE_VERSION=retained[0])
    check_business('v2')
    remove()
    step('删除清单，按版本对恢复并重建清单')
    latest.unlink()
    ready()
    check_business('v4')
    assert current() == retained[-1]
    remove()
    step('损坏最新包，拒绝显式恢复，自动回退到 v3')
    (pairs / (retained[-1] + '.tar.gz')).write_bytes(b'broken')
    rejected('归档不完整或校验失败', outage=True, RESTORE_VERSION=retained[-1])
    ready()
    check_business('v3')
    remove()
    step('全部归档损坏，禁止空初始化')
    for path in pairs.glob('*.tar.gz'):
        path.write_bytes(b'broken')
    rejected('找不到可恢复的完整配置', outage=True)
    step('停止 S3，观察启动重试期间的业务端口')
    docker('stop', '-t', '5', storage)
    rejected('rclone lsjson', outage=True, S3_PREFIX='timer')
    step('集成测试通过')


if __name__ == '__main__':
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))
    docker('network', 'create', '--internal', network)
    try:
        test()
    except Exception:
        for name in (app, storage):
            state = docker('inspect', '-f', '{{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}}', name, check=False)
            if state:
                step(f'{name} {state}')
                print(logs(name)[-5000:])
        raise
    finally:
        docker('rm', '-fv', app, storage, check=False)
        docker('network', 'rm', network, check=False)
