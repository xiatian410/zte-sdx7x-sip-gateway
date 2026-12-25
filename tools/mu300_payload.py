"""Assemble plugin-owned MU300 audio assets, without device access."""
import hashlib
import json
from pathlib import Path
import tarfile


PREFIX = 'usr/lib/e5-sip/mu300-audio/'


def payload(candidate, firmware):
    firmware = Path(firmware)
    image = firmware.read_bytes()
    if not image or len(image) % 4096:
        raise ValueError('MU300 DSP image must be nonempty and page aligned')
    members = {}
    with tarfile.open(candidate) as archive:
        for member in archive:
            path = Path(member.name)
            if not member.isfile() or path.is_absolute() or '..' in path.parts or member.name in members:
                raise ValueError('Unsafe or duplicate MU300 audio member')
            members[member.name] = archive.extractfile(member).read()
    record = json.loads(members['BUILD.json'])
    if record.get('format') != 1 or not record.get('load_order') or set(record['load_order']) != set(record['modules']):
        raise ValueError('Incomplete MU300 audio module receipt')
    for row in record['modules'].values():
        if row['file'] not in members or hashlib.sha256(members[row['file']]).hexdigest() != row['sha256']:
            raise ValueError('Missing or changed MU300 audio module')
    members['agdsp.bin'] = image
    # Integrity/provenance receipt only; never a running-firmware allowlist.
    members['FIRMWARE.json'] = (json.dumps({
        'format': 1, 'firmware_sha256': hashlib.sha256(image).hexdigest(),
        'firmware_source': 'https://github.com/dikeckaan/mu300-audio-firmware/releases/download/v1.0/agdsp.bin',
        'firmware_origin': 'donor AUDCP image; not MU300 stock firmware',
    }, indent=2) + '\n').encode()
    return {PREFIX + name: data for name, data in members.items()}
