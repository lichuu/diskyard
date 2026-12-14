"""Guest-only experiment. The trial VM owns the whole fixture, including leftovers."""

from contextlib import ExitStack
import errno
import os
from pathlib import Path
import shutil
import sys
import tempfile

INITIAL = b"A" * 65536
LATE = b"B" * 32768


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def write_and_sync(handle, data):
    require(handle.write(data) == len(data), "short write")
    handle.flush()
    os.fsync(handle.fileno())


def naive_move(source, target, expected):
    """Intentionally unsafe copy/unlink. Never use this as a mover."""
    with source.open("rb") as src, target.open("xb") as dst:
        shutil.copyfileobj(src, dst)
        dst.flush()
        os.fsync(dst.fileno())
        os.fchown(dst.fileno(), os.fstat(src.fileno()).st_uid, os.fstat(src.fileno()).st_gid)
    require(target.read_bytes() == expected, "copy mismatch before unlink")
    source.unlink()


def probe(view, defer, shared=False):
    # The merged path and the physical path alias one another. Create only
    # through the client, then check where the file actually landed.
    name = Path(tempfile.mkdtemp(dir=view)).name
    client = view / name / "probe.bin"
    source = Path("fast/files") / name / client.name
    target = Path("slow/files") / name / client.name
    target.parent.mkdir()
    if view == Path("pool"):
        os.chown(source.parent, 65534, 65534)
    owner = source.parent.stat()
    os.chown(target.parent, owner.st_uid, owner.st_gid)
    with ExitStack() as stack:
        writer = stack.enter_context(client.open("xb+", buffering=0))
        if view == Path("pool"):
            os.fchown(writer.fileno(), 65534, 65534)
        writers = [writer]
        write_and_sync(writer, INITIAL)
        require(client.read_bytes() == source.read_bytes() == INITIAL, "wrong initial placement")
        require(not target.exists(), "unexpected destination")
        if shared:
            for protocol in ("smb", "nfs"):
                path = Path(protocol) / name / client.name
                writers.append(stack.enter_context(path.open("rb+", buffering=0)))
        original = stack.enter_context(source.open("rb", buffering=0))
        if not defer:
            naive_move(source, target, INITIAL)
        full = INITIAL
        for index, handle in enumerate(reversed(writers)):
            chunk = bytes([66 + index]) * len(LATE)
            handle.seek(len(full))
            write_and_sync(handle, chunk)
            # Even a read on the same NFS handle can see the replacement.
            # Inspect the original inode independently of client path resolution.
            original.seek(len(full))
            require(original.read(len(chunk)) == chunk, f"missing write from {handle.name}")
            full += chunk
    if defer:
        naive_move(source, target, full)

    expected = full if defer else INITIAL
    if shared:
        view = "combined"
    reopened = client.read_bytes()
    physical = target.read_bytes()
    print(f"{view} {'deferred' if defer else 'naive'}: acknowledged={len(full)} "
          f"reopened={len(reopened)} destination={len(physical)}", flush=True)
    require(reopened in (expected, full), "unexpected immediate read")
    require(not source.exists() and physical == expected,
            "control failed" if defer else "loss not reproduced exactly")
    with Path("cases").open("a") as cases:
        print(view, name, int(defer), file=cases)


def rename_during_copy():
    client = Path("pool/upload")
    client.write_bytes(INITIAL)
    source = Path("fast/files/upload")
    with source.open("rb") as reader, Path("slow/staging").open("xb") as stage:
        stage.write(reader.read(1024))
        client.rename("pool/finished")
        client.write_bytes(LATE)
        shutil.copyfileobj(reader, stage)
        require(not os.path.samestat(os.fstat(reader.fileno()), source.stat()),
                "expected a different file at the original name")
    require(Path("slow/staging").read_bytes() == Path("pool/finished").read_bytes() == INITIAL
            and source.read_bytes() == LATE, "rename fixture failed")
    print("rename: exact copy verified, but unlinking the original name would delete a new file")


def placement():
    # Reserve space outside the merged tree on these disposable loop devices.
    with ExitStack() as stack:
        for branch in ("fast", "slow", "other"):
            client = Path("pool") / f"placed-{branch}"
            client.write_bytes(b"initial")
            require((Path(branch) / "files" / client.name).read_bytes() == b"initial",
                    f"wrong placement for {client}")
            if branch != "other":
                filler = stack.enter_context((Path(branch) / "reserve").open("xb"))
                os.posix_fallocate(filler.fileno(), 0, shutil.disk_usage(branch).free - 8 * 1024**2)
        with Path("pool/placed-fast").open("ab") as existing:
            write_and_sync(existing, b"-append")
        require(Path("fast/files/placed-fast").read_bytes() == b"initial-append",
                "existing file moved during append")
    print("placement: fast -> slow -> other, existing file stayed on fast", flush=True)
    with Path("pool/placed-fast").open("ab", buffering=0) as existing:
        try:
            for _ in range(8192):
                write_and_sync(existing, INITIAL[:4096])
        except OSError as exc:
            if exc.errno != errno.ENOSPC:
                raise
        else:
            raise RuntimeError("expected mid-write ENOSPC")
    require(all(not Path(branch, "files/placed-fast").exists() for branch in ("slow", "other")),
            "unexpected relocation after running out of space")
    print("placement: full device returned ENOSPC on append despite free space elsewhere")


def check():
    cases = Path("cases").read_text().splitlines()
    require(len(cases) == 8, "incomplete experiment")
    for case in cases:
        view, name, defer = case.split()
        full = INITIAL + LATE
        if view == "combined":
            full += b"C" * len(LATE) + b"D" * len(LATE)
        expected = full if int(defer) else INITIAL
        for root in ("slow/files", "pool", "smb", "nfs"):
            data = (Path(root) / name / "probe.bin").read_bytes()
            require(data == expected, f"{case} via {root}: got {len(data)} bytes after reconnect")
        print(f"{view} deferred={defer} after reconnect: {len(expected)} bytes", flush=True)


if __name__ == "__main__":
    require(Path.cwd().parent == Path("/srv") and Path.cwd().name.startswith("cache-trial."),
            "run through the disposable cache trial")
    for path in ("fast", "slow", "other", "pool", "smb", "nfs"):
        require(os.path.ismount(path), f"missing fixture mount: {path}")
    if sys.argv[1:] == ["check"]:
        check()
        rename_during_copy()
        placement()
        sys.exit()
    for root in ("pool", "smb", "nfs"):
        for deferred in (True, False):
            probe(Path(root), deferred)
    for deferred in (True, False):
        probe(Path("pool"), deferred, shared=True)
