#!/usr/bin/env python3
"""Check the deployment contract for shared and bundled COSI installations."""
import subprocess

for mode in ('driver', 'bundled'):
    for crds in ('false', 'true'):
        result = subprocess.run(['helm', 'template', 'test', 'chart', '--include-crds',
            '--set', f'mode={mode}', '--set', f'crds.install={crds}'],
            check=True, capture_output=True, text=True).stdout
        assert result.count('kind: CustomResourceDefinition\n') == (5 if crds == 'true' else 0)
        assert result.count('kind: Deployment\n') == 1
        assert f'--cosi-controller={str(mode == "bundled").lower()}' in result
for invalid in ('mode=typo', 'cosiController=true'):
    result = subprocess.run(['helm', 'template', 'test', 'chart', '--set', invalid], capture_output=True)
    assert result.returncode != 0, f'invalid chart setting accepted: {invalid}'
print('Chart modes and CRD opt-in verified')
