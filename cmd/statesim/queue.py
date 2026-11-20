#!/usr/bin/env python3
"""Run isolated statesim experiments sequentially; stop on any incomplete run."""

import argparse
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time
from datetime import datetime, timezone


def now():
    return datetime.now(timezone.utc).isoformat()


def identity(pid):
    """Distinguish exited/reused PIDs, including across host reboots (Linux)."""
    try:
        fields = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
        if fields[0] == "Z":
            return None
        return {"pid": pid, "start_ticks": fields[19],
                "boot_id": Path("/proc/sys/kernel/random/boot_id").read_text().strip()}
    except FileNotFoundError:
        return None


def publish(path, value):
    temp = path.with_suffix(path.suffix + ".tmp")
    with temp.open("w") as out:
        json.dump(value, out, indent=2)
        out.write("\n")
        out.flush()
        os.fsync(out.fileno())
    os.replace(temp, path)
    fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as src:
        for chunk in iter(lambda: src.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def flag(argv, name, default=None):
    values = []
    for index, arg in enumerate(argv[1:], 1):
        if arg in ("-" + name, "--" + name):
            values.append(argv[index + 1])
        elif arg.startswith(("-" + name + "=", "--" + name + "=")):
            values.append(arg.split("=", 1)[1])
    if not values and default is not None:
        return default
    if len(values) != 1:
        raise ValueError(f"explicit, unique -{name} is required")
    return values[0]


def careful_run(argv):
    values = [arg.partition("=")[2] or "true" for arg in argv
              if arg.split("=", 1)[0] in ("-careful-run", "--careful-run")]
    if len(values) > 1 or any(value not in ("true", "false") for value in values):
        raise ValueError("use one -careful-run=true or -careful-run=false")
    return values == ["true"]


def database_path(job):
    argv = job["argv"]
    if careful_run(argv):
        if flag(argv, "db-dir", "") or job.get("clone_from"):
            raise ValueError("careful-run cannot use db-dir or clone_from")
        # Queue plans use explicit paths even where the CLI has defaults.
        return Path(flag(argv, "root")) / "dbs" / "careful-run"
    return Path(flag(argv, "db-dir", "")) if flag(argv, "db-dir", "") else Path(flag(argv, "datadir")) / "chaindata"


def source_database(origin):
    description = json.loads((origin / "replay.json").read_text())
    db = Path(description.get("DatabasePath") or origin / "chaindata")
    owner = db / "statesim-results"
    if owner.exists() and owner.read_text() != str(origin.resolve()):
        raise ValueError("source database has been reused by another experiment")
    if db != origin / "chaindata" and not owner.exists():
        raise ValueError("source database is missing its result-directory marker")
    return db


def completed(datadir, target):
    """An exit code of zero can also mean a deliberate early stop."""
    path = datadir / "simblocks.jsonl"
    with path.open("rb") as src:
        size = src.seek(0, os.SEEK_END)
        src.seek(max(0, size - 65536))
        tail = src.read()
    if not tail.endswith(b"\n"):
        raise ValueError(f"incomplete result tail: {path}")
    last = json.loads(tail.splitlines()[-1])
    if last.get("Type") != "complete" or last.get("Head") != target:
        raise ValueError(f"missing completion at block {target}: {path}")
    checkpoint = json.loads((datadir / "checkpoint.json").read_text())
    if checkpoint["Head"]["Number"] != target:
        raise ValueError(f"checkpoint does not match block {target}: {datadir}")


def preflight(job):
    argv = job["argv"]
    binary = Path(argv[0])
    datadir = Path(flag(argv, "datadir"))
    database = database_path(job)
    blocks = Path(flag(argv, "blocks"))
    target = int(flag(argv, "until"))
    if not all(p.is_absolute() for p in (binary, datadir, database, blocks, Path(job["cwd"]))):
        raise ValueError("binary, datadir, database, blocks and cwd must be absolute paths")
    if datadir.resolve().is_relative_to(database.resolve()):
        raise ValueError("results must be outside the database directory")
    resume = [arg for arg in argv if arg.split("=", 1)[0] in ("-resume", "--resume")]
    source = job.get("clone_from")
    if bool(resume) != bool(source) or (resume and resume not in (["-resume"], ["-resume=true"])):
        raise ValueError("-resume requires clone_from; existing output DBs are never reused")
    if source:
        origin = Path(source["datadir"])
        if not origin.is_absolute() or not source_database(origin).is_dir():
            raise ValueError("clone source must be an absolute checkpoint directory")
        if digest(origin / "checkpoint.json") != source["checkpoint_sha256"]:
            raise ValueError("source checkpoint changed")
        saved = json.loads((origin / "checkpoint.json").read_text())
        description = json.loads((origin / "replay.json").read_text())
        if saved.get("StateScheme") != "hash" or description.get("NonArchive") or not description["Replay"].get("StateOnly"):
            raise ValueError("checkpoint clones currently require archive, state-only hashdb")
        completed(origin, saved["Head"]["Number"])
        if target <= saved["Head"]["Number"]:
            raise ValueError("clone target must exceed the source head")
    if target <= 0 or not blocks.is_file() or not Path(job["cwd"]).is_dir():
        raise ValueError("invalid target, input file or working directory")
    if not os.access(binary, os.X_OK) or digest(binary) != job["binary_sha256"]:
        raise ValueError(f"executable missing or changed: {binary}")
    if datadir.exists():
        raise ValueError(f"refusing to reuse an existing output directory: {datadir}")
    if database.exists() and not careful_run(argv):
        raise ValueError(f"refusing to reuse an existing database: {database}")
    # The existing parent also anchors the expected output filesystem.
    if not datadir.parent.is_dir():
        raise ValueError(f"output parent must already exist: {datadir.parent}")
    if shutil.disk_usage(datadir.parent).free < job.get("min_free_gib", 0) * 2**30:
        raise ValueError(f"insufficient free disk space: {datadir.parent}")
    db_parent = database.parent
    while not db_parent.exists():
        db_parent = db_parent.parent
    if shutil.disk_usage(db_parent).free < job.get("min_free_gib", 0) * 2**30:
        raise ValueError(f"insufficient free database space: {db_parent}")
    return datadir, target


def clone_checkpoint(job, datadir):
    """Reflink a closed DB, preserving the source and sharing no writable files."""
    source = job["clone_from"]
    origin = Path(source["datadir"])
    original_db, database = source_database(origin), database_path(job)
    with Path(str(original_db) + ".statesim-lock").open("a+") as guard, (original_db / "LOCK").open("r+b") as lock:
        fcntl.flock(guard, fcntl.LOCK_EX | fcntl.LOCK_NB)
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        fcntl.lockf(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # Recheck after locking in case the source ran since preflight.
        preflight(job)
        datadir.mkdir()
        database.parent.mkdir(parents=True, exist_ok=True)
        subprocess.run(["cp", "-a", "--reflink=always", "--no-target-directory",
                        str(original_db), str(database)], check=True)
        for name in ("replay.json", "checkpoint.json"):
            shutil.copy2(origin / name, datadir / name)
        if json.loads((datadir / "checkpoint.json").read_text()).get("OwnerIDs"):
            shutil.copy2(origin / "owner_ids.log", datadir / "owner_ids.log")
        description = json.loads((datadir / "replay.json").read_text())
        description["DatabasePath"] = str(database.resolve())
        publish(datadir / "replay.json", description)
        (database / "statesim-results").write_text(str(datadir.resolve()))
        # Earlier result rows remain in the source; this run records only its
        # resumed interval with a new RunID and freshly sampled engine counters.
        (datadir / "simblocks.jsonl").touch()
        publish(datadir / "clone.json", {**source, "created_at": now(), "method": "reflink"})


def predecessor_queue(after, lock_path):
    path = Path(after["plan"])
    if not path.is_absolute() or digest(path) != after["plan_sha256"]:
        raise ValueError("predecessor queue plan missing or changed")
    plan = json.loads(path.read_text())
    if plan.get("version") != 1 or not plan.get("jobs") or Path(plan["lock_file"]).resolve() != lock_path.resolve():
        raise ValueError("predecessor queue must use the same experiment lock")
    state = json.loads(path.with_suffix(".state.json").read_text())
    if state["plan_sha256"] != after["plan_sha256"]:
        raise ValueError("predecessor queue state belongs to a different plan")
    return plan, state


def run(plan_path, check=False, poll=30):
    raw = plan_path.read_bytes()
    plan = json.loads(raw)
    if plan.get("version") != 1 or not plan.get("jobs"):
        raise ValueError("expected version=1 and nonempty jobs")
    state_path = plan_path.with_suffix(".state.json")
    plan_hash = hashlib.sha256(raw).hexdigest()
    lock_path = Path(plan["lock_file"])
    if not lock_path.is_absolute():
        raise ValueError("lock_file must be an absolute path shared by all experiment queues")
    after_queue = plan.get("after_queue")
    if after_queue and plan.get("after"):
        raise ValueError("use only one predecessor: after or after_queue")
    with Path(str(plan_path) + ".lock").open("a+") as registration, lock_path.open("a+") as lock:
        # A successor may wait outside the shared experiment lock, but only
        # one runner may own its plan/state file while doing so.
        fcntl.flock(registration, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # The child inherits this lock: killing the runner cannot allow another
        # queue to start a benchmark while its orphaned child is still running.
        if not after_queue:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        state = {"plan_sha256": plan_hash}
        if state_path.exists():
            state = json.loads(state_path.read_text())
            if state["plan_sha256"] != plan_hash:
                raise ValueError("plan changed since registration; use a new plan file")
            if state["status"] == "complete":
                print("Queue already completed; nothing to run.", flush=True)
                return
            if state["status"] != "waiting":
                raise ValueError("previous queue did not finish; inspect its state before retrying")

        def status(value, **fields):
            state.update(status=value, updated_at=now(), **fields)
            publish(state_path, state)
            print(f"{state['updated_at']} {value}: {fields}", flush=True)

        child = None
        try:
            outputs = []
            databases = {}
            for job in plan["jobs"]:
                datadir, _ = preflight(job)
                outputs.append(datadir.resolve())
                db = database_path(job).resolve()
                reusable = careful_run(job["argv"])
                if db in databases and not (databases[db] and reusable):
                    raise ValueError("only careful-run jobs may share a database directory")
                databases[db] = reusable
            if len(outputs) != len(set(outputs)):
                raise ValueError("jobs must have distinct output directories")
            after = plan.get("after")
            if after and any(p == Path(after["datadir"]).resolve() for p in outputs):
                raise ValueError("output must not overwrite the predecessor")
            if after_queue:
                previous, _ = predecessor_queue(after_queue, lock_path)
                previous_outputs = {Path(flag(j["argv"], "datadir")).resolve() for j in previous["jobs"]}
                if previous_outputs.intersection(outputs):
                    raise ValueError("output must not overwrite the predecessor queue")
            if check:
                print("Preflight passed. No experiment started.", flush=True)
                return
            if after_queue:
                status("waiting", predecessor_queue=after_queue)
                heartbeat = 0
                while identity(after_queue["process"]["pid"]) == after_queue["process"]:
                    if time.monotonic() >= heartbeat:
                        print(f"{now()} waiting for predecessor queue PID {after_queue['process']['pid']}", flush=True)
                        heartbeat = time.monotonic() + 600
                    time.sleep(poll)
                previous, previous_state = predecessor_queue(after_queue, lock_path)
                if previous_state["status"] != "complete":
                    raise ValueError("predecessor queue did not complete; successor will not start")
                for job in previous["jobs"]:
                    completed(Path(flag(job["argv"], "datadir")), int(flag(job["argv"], "until")))
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            if after:
                status("waiting", predecessor=after)
                heartbeat = 0
                while identity(after["process"]["pid"]) == after["process"]:
                    if time.monotonic() >= heartbeat:
                        print(f"{now()} waiting for predecessor PID {after['process']['pid']}", flush=True)
                        heartbeat = time.monotonic() + 600
                    time.sleep(poll)
                if Path(after["exit_file"]).read_text().strip() != "0":
                    raise ValueError("predecessor failed; successor will not start")
                completed(Path(after["datadir"]), after["target"])
            for index, job in enumerate(plan["jobs"]):
                datadir, target = preflight(job)
                status("starting", job_index=index, argv=job["argv"])
                if job.get("clone_from"):
                    status("cloning", source=job["clone_from"]["datadir"])
                    clone_checkpoint(job, datadir)
                child = subprocess.Popen(job["argv"], cwd=job["cwd"],
                                         env={**os.environ, **job.get("env", {})},
                                         pass_fds=(lock.fileno(),), start_new_session=True)
                status("running", child=identity(child.pid), child_pid=child.pid)
                code = child.wait()
                child = None
                status("checking", exit_code=code)
                if code != 0:
                    raise ValueError(f"job {index} exited with code {code}")
                completed(datadir, target)
                status("job_complete", head=target)
            status("complete")
        except BaseException as error:
            if child is not None and child.poll() is None:
                child.send_signal(signal.SIGTERM)
                child.wait()  # statesim finishes its batch and closes its DB.
            if not check:
                status("cancelled" if isinstance(error, KeyboardInterrupt) else "failed",
                       error=str(error) or type(error).__name__)
            raise


def interrupted(*_):
    raise KeyboardInterrupt


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("plan", type=Path)
    parser.add_argument("--check", action="store_true", help="check inputs without starting or waiting")
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, interrupted)
    try:
        run(args.plan.resolve(), args.check)
        return 0
    except KeyboardInterrupt:
        return 130
    except Exception as error:
        print(f"Queue stopped: {error}", file=sys.stderr, flush=True)
        return 1


if __name__ == "__main__":
    sys.exit(main())
