import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
import zipfile


class PackageTest(unittest.TestCase):
    def test_excludes_obsolete_runtime_files(self):
        source = Path(__file__).resolve().parents[1]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in ('manifest.json', 'LICENSE', 'NOTICE', 'scripts/package.py', 'tools/authorize.go'):
                dest = root / name
                dest.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(source / name, dest)
            for name in ('dist/ui/index.js', 'backend/obsolete.py', 'dist/backend/obsolete.py', 'dist/bin/old-worker'):
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(b'fixture')
            shutil.copyfile('/bin/true', root / 'dist/bin/server')
            command = [sys.executable, str(root / 'scripts/package.py')]
            subprocess.run(command, check=True)
            with zipfile.ZipFile(next((root / 'dist').glob('*.zip'))) as archive:
                files = {'bin/server', 'ui/index.js', 'NOTICE', 'LICENSE', 'backend/authorize.go'}
                self.assertEqual((archive.getinfo('bin/server').external_attr >> 16) & 0o777, 0o755)
                self.assertEqual(set(archive.namelist()), files | {'manifest.json'})
                self.assertEqual(set(json.loads(archive.read('manifest.json'))['files']), files)
            (root / 'dist/ui/old-tool').write_text('#!/usr/bin/env python3\n')
            self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)
            (root / 'dist/ui/old-tool').unlink()
            (root / 'dist').rename(root / 'other-build')
            (root / 'dist').symlink_to('other-build', target_is_directory=True)
            self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)
            (root / 'dist').unlink()
            (root / 'other-build').rename(root / 'dist')
            (root / 'tools/authorize.go').rename(root / 'tools/saved.go')
            (root / 'tools/authorize.go').symlink_to('saved.go')
            self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)
            (root / 'tools/authorize.go').unlink()
            (root / 'tools/saved.go').rename(root / 'tools/authorize.go')
            server = root / 'dist/bin/server'
            with server.open('r+b') as handle:
                handle.seek(16)
                handle.write((1).to_bytes(2, 'little'))  # ET_REL
            self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)


if __name__ == '__main__':
    unittest.main()
