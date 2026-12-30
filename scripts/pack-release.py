"""Build stable archives regardless of staging order, umask, owner or timestamps."""

import gzip
import sys
import tarfile
import zipfile
from pathlib import Path

stage, output = map(Path, sys.argv[1:])
files = sorted(stage.iterdir())
if (stage / 'lune.exe').exists():
    with zipfile.ZipFile(output / (stage.name + '.zip'), 'w') as archive:
        for path in files:
            entry = zipfile.ZipInfo(f'{stage.name}/{path.name}')
            entry.create_system = 3
            entry.external_attr = 0o100644 << 16
            archive.writestr(entry, path.read_bytes(), compress_type=zipfile.ZIP_DEFLATED)
else:
    with (output / (stage.name + '.tar.gz')).open('wb') as raw, \
            gzip.GzipFile(filename='', mode='wb', fileobj=raw, mtime=0, compresslevel=6) as stream, \
            tarfile.open(fileobj=stream, mode='w|') as archive:
        for path in files:
            entry = tarfile.TarInfo(f'{stage.name}/{path.name}')
            entry.mode = 0o755 if path.name in ('lune', 'lune-sandbox', 'engram') else 0o644
            entry.size = path.stat().st_size
            with path.open('rb') as source:
                archive.addfile(entry, source)
