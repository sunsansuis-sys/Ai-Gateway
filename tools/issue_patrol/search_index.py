"""Content-addressed membership index for offline worktree Issue searches."""
from collections import defaultdict
import hashlib
import os
from pathlib import Path
import tempfile


class SearchIndex:
    """Store positive and negative term matches per source digest, never source text."""
    def __init__(self, files, directory):
        self.directory = Path(directory)
        self.directory.mkdir(parents=True, exist_ok=True)
        self.blobs = defaultdict(list)
        for name, data in files.items():
            self.blobs[hashlib.sha256(data).digest()].append(name)
        self.files = files
        self.results = {}
        self.stats = dict(unique_blobs=len(self.blobs), reused=0, scanned=0, repeated_terms=0)

    def search(self, needle):
        if needle in self.results:
            self.stats['repeated_terms'] += 1
            return self.results[needle]
        key = hashlib.sha256(b'lower-ascii-v1\0' + needle).hexdigest()
        path = self.directory / key
        prior = {}
        if path.is_file():
            raw = path.read_bytes()
            if len(raw) % 33 == 32 and hashlib.sha256(raw[32:]).digest() == raw[:32]:
                prior = {raw[i:i+32]: raw[i+32] for i in range(32, len(raw), 33)}
        hits = set()
        records = bytearray()
        refresh = len(prior) != len(self.blobs)
        for digest, names in self.blobs.items():
            if digest in prior:
                match = prior[digest]
                self.stats['reused'] += 1
            else:
                refresh = True
                match = needle in self.files[names[0]]
                self.stats['scanned'] += 1
            if match:
                hits.update(names)
            records.extend(digest)
            records.append(match)
        if refresh:
            with tempfile.NamedTemporaryFile(dir=self.directory, delete=False) as tmp:
                tmp.write(hashlib.sha256(records).digest())
                tmp.write(records)
            os.replace(tmp.name, path)
        self.results[needle] = hits
        return hits
