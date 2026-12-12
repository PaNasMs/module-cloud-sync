import subprocess, hashlib, json, os, pathlib, re, zipfile
root = pathlib.Path(__file__).resolve().parents[1]
m = json.loads((root / 'manifest.json').read_text())
arch = subprocess.check_output(['go', 'env', 'GOARCH'], text=True).strip()
if arch not in ('arm64', 'amd64'):
    raise ValueError('Unsupported module architecture')
if (root / 'dist').is_symlink():
    raise ValueError('Unexpected dist symlink')
server = root / 'dist/bin/server'
if server.is_symlink() or server.parent.is_symlink():
    raise ValueError('Unexpected server symlink')
server_bytes = server.read_bytes()
if (len(server_bytes) < 64 or server_bytes[:7] != b'\x7fELF\x02\x01\x01'
        or int.from_bytes(server_bytes[16:18], 'little') not in (2, 3)
        or int.from_bytes(server_bytes[18:20], 'little') != {'arm64': 183, 'amd64': 62}[arch]):
    raise ValueError('Expected an ELF executable for the build architecture')
m['architecture'] = arch
assert os.environ.get('GITHUB_REF_TYPE') != 'tag' or os.environ['GITHUB_REF_NAME'] == 'v'+m['version'], 'Tag must match manifest version'
payload = {
    'bin/server': server_bytes,
    'LICENSE': (root / 'LICENSE').read_bytes(),
    'NOTICE': (root / 'NOTICE').read_bytes(),
}
ui = root / 'dist/ui'
if ui.is_symlink() or not (ui / 'index.js').is_file():
    raise ValueError('Build the module UI first')
for path in sorted(ui.rglob('*')):
    if path.is_symlink():
        raise ValueError(f'Unexpected UI symlink: {path}')
    if path.is_file():
        data = path.read_bytes()
        if path.suffix.lower() in {'.py', '.pyc', '.pyo'} or '__pycache__' in path.parts or re.match(rb'^#![^\r\n]*\bpython(?:[23](?:\.\d+)*)?\b', data):
            raise ValueError(f'Unexpected Python file in UI: {path}')
        payload[path.relative_to(root / 'dist').as_posix()] = data
helper = root / 'tools/authorize.go'
if helper.is_symlink() or helper.parent.is_symlink():
    raise ValueError('Unexpected authorization helper symlink')
payload['backend/authorize.go'] = helper.read_bytes()
m['files'] = {name:hashlib.sha256(data).hexdigest() for name,data in payload.items()}
dest = root / 'dist' / f"{m['id']}-{m['version']}-{arch}.unsigned.zip"
with zipfile.ZipFile(dest, 'w', zipfile.ZIP_DEFLATED) as archive:
    manifest = json.dumps(m, sort_keys=True, separators=(',', ':'), ensure_ascii=False)
    for name, data in [('manifest.json', manifest), *sorted(payload.items())]:
        entry = zipfile.ZipInfo(name)
        entry.create_system = 3
        entry.external_attr = (0o100755 if name == 'bin/server' else 0o100644) << 16
        archive.writestr(entry, data, compress_type=zipfile.ZIP_DEFLATED)
