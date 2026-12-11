import struct, subprocess, hashlib, json, os, pathlib, re, zipfile
root = pathlib.Path(__file__).resolve().parents[1]
m = json.loads((root / 'manifest.json').read_text())
arch = subprocess.check_output(['go', 'env', 'GOARCH'], text=True).strip()
assert arch in ('arm64', 'amd64'), 'Unsupported module architecture'
server = root / 'dist/bin/server'
if server.is_symlink() or server.parent.is_symlink():
    raise ValueError('Unexpected server symlink')
server_bytes = server.read_bytes()
header = server_bytes[:20]
assert header[:6] == b'\x7fELF\x02\x01' and len(header) == 20 and struct.unpack('<H', header[18:20])[0] == {'arm64':183, 'amd64':62}[arch], 'Binary architecture does not match build target'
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
payload['backend/authorize.go'] = (root / 'tools/authorize.go').read_bytes()
m['files'] = {name:hashlib.sha256(data).hexdigest() for name,data in payload.items()}
with zipfile.ZipFile(root/'dist'/(m['id']+'-'+m['version']+'-'+arch+'.unsigned.zip'),'w',zipfile.ZIP_DEFLATED) as z:
 z.writestr('manifest.json',json.dumps(m,sort_keys=True,separators=(',',':'),ensure_ascii=False))
 for name,data in sorted(payload.items()):z.writestr(name,data)
