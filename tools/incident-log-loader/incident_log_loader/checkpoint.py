"""Checkpoint file: where a run may resume, written atomically after each acknowledged batch.

The position is (file index, records handled in that file). Records are sent
in input order by one sender, so everything before the position has either
been acknowledged by ingestion or rejected and counted. A crash between a
successful POST and the checkpoint write re-sends at most that batch on
resume; the batch's deterministic Idempotency-Key makes ingestion replay the
stored response instead of writing again (and object_id upserts make a
re-send harmless even when batching differs).

The run's identity (mapping hash, tenant, object type, ingestion URL, input
files with their size and a hash of their first 64 KiB, the period filter and
the pseudonymisation key fingerprint) must match to resume; otherwise the
loader refuses and asks for --restart.
"""
from __future__ import annotations

from dataclasses import dataclass, field
import errno
import hashlib
import json
import os
from pathlib import Path
import tempfile
from typing import Any

VERSION = 1
HEAD_BYTES = 64 * 1024


class CheckpointMismatch(RuntimeError):
    pass


def file_identity(path: Path) -> dict[str, Any]:
    stat = path.stat()
    with open(path, "rb") as handle:
        head = handle.read(HEAD_BYTES)
    return {"name": path.name, "size": stat.st_size, "head_sha256": hashlib.sha256(head).hexdigest()}


@dataclass
class Checkpoint:
    identity: dict[str, Any]
    file_index: int = 0
    records_done: int = 0
    completed: bool = False
    counters: dict[str, Any] = field(default_factory=dict)

    def to_json(self) -> dict[str, Any]:
        return {"version": VERSION, "identity": self.identity, "file_index": self.file_index,
                "records_done": self.records_done, "completed": self.completed, "counters": self.counters}


def load(path: Path, identity: dict[str, Any]) -> Checkpoint | None:
    if not path.exists():
        return None
    try:
        document = json.loads(path.read_text("utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise CheckpointMismatch(f"checkpoint {path} is unreadable ({type(error).__name__}); "
                                 "fix or remove it, or pass --restart") from None
    if document.get("version") != VERSION:
        raise CheckpointMismatch(f"checkpoint {path} has version {document.get('version')}, expected {VERSION}")
    stored = document.get("identity")
    if stored != identity:
        differing = sorted(k for k in set(identity) | set(stored or {}) if (stored or {}).get(k) != identity.get(k))
        raise CheckpointMismatch(f"checkpoint {path} belongs to a different run (differs in: {', '.join(differing)}); "
                                 "pass --restart to start over, or use another --checkpoint")
    return Checkpoint(identity=identity, file_index=int(document["file_index"]),
                      records_done=int(document["records_done"]), completed=bool(document["completed"]),
                      counters=dict(document.get("counters") or {}))


def save(path: Path, checkpoint: Checkpoint) -> None:
    """Write via a temporary file, fsync, then rename, so a crash leaves the old or the new file."""
    path.parent.mkdir(parents=True, exist_ok=True)
    payload = json.dumps(checkpoint.to_json(), indent=2, sort_keys=True).encode("utf-8")
    fd, tmp = tempfile.mkstemp(prefix=f".{path.name}.", dir=str(path.parent))
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(payload)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass
        raise
    _fsync_directory(path.parent)


def _fsync_directory(directory: Path) -> None:
    # Makes the rename itself durable. Some platforms and file systems do not support fsync on a
    # directory (EINVAL/EBADF/EISDIR); there the rename is still atomic, only its durability across a
    # power loss is up to the file system, which is all such a platform offers.
    try:
        dir_fd = os.open(str(directory), os.O_RDONLY)
    except OSError:
        return
    try:
        os.fsync(dir_fd)
    except OSError as error:
        if error.errno not in (errno.EINVAL, errno.EBADF, errno.EISDIR, errno.ENOTSUP):
            raise
    finally:
        os.close(dir_fd)
