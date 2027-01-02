"""Expose the candidate as Go modules without editing the consumer's module graph."""

import json
import subprocess
import sys
import zipfile
from pathlib import Path

proxy = Path(sys.argv[1])
root = 'github.com/afterlune/lune'
app = json.loads(subprocess.check_output(['go', 'mod', 'edit', '-json', 'app/go.mod']))
if app.get('Replace'):
    sys.exit('app/go.mod must be usable outside the workspace')
kernel_version, = (dep['Version'] for dep in app['Require'] if dep['Path'] == root)
app_version = 'v' + Path('app/internal/release/VERSION').read_text().strip()
sources = subprocess.check_output(['git', 'ls-files', '-z', '--cached', '--others', '--exclude-standard'])
paths = [Path(name) for name in sources.decode().split('\0') if name]
# A module archive ends at the next go.mod, even for modules outside go.work.
roots = {path.parent for path in paths if path.name == 'go.mod' and path.is_file()}
for module, version, base in [(root, kernel_version, Path('.')), (root + '/app', app_version, Path('app'))]:
    directory = proxy / module / '@v'
    directory.mkdir(parents=True)
    (directory / 'list').write_text(version + '\n')
    (directory / (version + '.info')).write_text(json.dumps({'Version': version, 'Time': '2000-01-01T00:00:00Z'}))
    (directory / (version + '.mod')).write_bytes((base / 'go.mod').read_bytes())
    with zipfile.ZipFile(directory / (version + '.zip'), 'w') as archive:
        for path in paths:
            if path.is_relative_to("native") or not path.is_file() or path.is_symlink():
                continue
            if next(parent for parent in path.parents if parent in roots) != base:
                continue
            archive.write(path, f'{module}@{version}/{path.relative_to(base)}')
