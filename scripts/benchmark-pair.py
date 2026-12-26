#!/usr/bin/env python3
"""Collect an immutable base/merge benchmark pair; never decide performance success.

This helper is executable authority: review its complete bytes and stage its hash
with the workflow context before adoption. Same-job execution is not a sandbox
against malicious repository code. Only reviewed sources belong in this lane.
"""

import hashlib
import json
import math
import os
from pathlib import Path
import platform
import re
import signal
import subprocess
import sys
import time


SHA = re.compile(r"[0-9a-f]{40}")
INPUTS = ("go.mod", "go.sum", "ui/package-lock.json")
ROUND_COUNT = 6
BENCHMARK = ["go", "test", "-bench=.", "-benchmem", "-count=1", "-run=^$", "-timeout=30m", "./..."]
LISTING = ["go", "test", "-list=^Benchmark", "./..."]
SONIC = "github.com/bytedance/sonic"
# Filename-to-mode semantics were reviewed against these exact module bytes.
# A new dependency version must be reviewed, not guessed to use the same backend.
SONIC_IDENTITY = {"Path": SONIC, "Version": "v1.15.4",
                  "Sum": "h1:FgtV/4aBHpla9AxuMpuuzVUpa/Cf3izufkxNmnEzdI8=",
                  "GoModSum": "h1:8e51yTPdY8M6t+vvGL1c2Y1xL9i+frEeIAQAEl75NUc="}
GO_ENV = ("GOVERSION", "GOOS", "GOARCH", "GOAMD64", "GOARM64", "CGO_ENABLED", "GOFLAGS", "GOWORK", "GOEXPERIMENT",
          "CC", "CXX", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS")


def demand(condition, message):
    if not condition:
        raise ValueError(message)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def save_json(path, value):
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def read_json(path):
    return json.loads(path.read_text(encoding="utf-8"))


def metadata(argv, directory):
    # Fixed metadata commands only. No shell, Git hooks, or repository executable.
    result = subprocess.run(["git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", *argv], cwd=directory,
                            check=True, capture_output=True, timeout=30)
    return result.stdout


def commit_identity(directory, ref="HEAD"):
    demand(ref == "HEAD" or SHA.fullmatch(ref), "invalid commit reference")
    sha = metadata(["rev-parse", ref], directory).decode().strip()
    raw = metadata(["cat-file", "commit", ref], directory)
    headers = raw.split(b"\n\n", 1)[0].decode("utf-8")
    trees = [line[5:] for line in headers.splitlines() if line.startswith("tree ")]
    parents = [line[7:] for line in headers.splitlines() if line.startswith("parent ")]
    demand(SHA.fullmatch(sha) and len(trees) == 1 and SHA.fullmatch(trees[0]) and
           all(SHA.fullmatch(parent) for parent in parents), "invalid Git identity")
    return {"sha": sha, "tree": trees[0], "parents": parents, "commitObjectSHA256": digest(raw)}


def input_hashes(directory):
    result = {}
    for name in INPUTS:
        file = directory / name
        demand(file.is_file() and not file.is_symlink(), "missing or symbolic input " + name)
        data = file.read_bytes()
        demand(data == metadata(["show", "HEAD:" + name], directory), "input differs from commit: " + name)
        result[name] = digest(data)
    return result


def source_clean(directory):
    demand(not metadata(["status", "--porcelain=v1", "--untracked-files=all", "--ignore-submodules=none"], directory),
           "checkout contains modified or untracked source")


def module_graph_bound(modules, directory):
    demand(modules and sum(item.get("Main") is True for item in modules) == 1, "module graph lacks one root")
    for item in modules:
        demand(not item.get("Error"), "incomplete module graph")
        replacement = item.get("Replace")
        if replacement and not replacement.get("Version"):
            path = replacement.get("Dir", "")
            demand(path and Path(path).resolve().is_relative_to(directory.resolve()), "local module replacement escapes checkout")


def expected_identity(environment):
    values = {key: environment.get("PAIR_" + key.upper(), "") for key in
              ("base", "head", "merge", "event", "ref", "repository", "run_id", "run_attempt")}
    demand(values["event"] == "pull_request" and re.fullmatch(r"refs/pull/[1-9][0-9]*/merge", values["ref"]),
           "paired measurements require the pull-request synthetic merge event")
    demand(all(SHA.fullmatch(values[key]) for key in ("base", "head", "merge")), "full immutable SHAs required")
    demand(re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", values["repository"]), "invalid repository")
    demand(all(re.fullmatch(r"[1-9][0-9]*", values[key]) for key in ("run_id", "run_attempt")), "invalid run identity")
    return values


def bind(expected, base, candidate):
    demand(base["sha"] == expected["base"], "base checkout drift")
    demand(candidate["sha"] == expected["merge"], "candidate is not the event merge SHA")
    demand(candidate["parents"] == [expected["base"], expected["head"]], "merge parents do not bind exact base and head")
    demand(expected["merge"] not in (expected["base"], expected["head"]), "bare head/base is not a synthetic merge")


def host_identity():
    raw = Path("/proc/cpuinfo").read_bytes()
    fields = {}
    for line in raw.decode().splitlines():
        key, separator, value = line.partition(":")
        key = key.strip()
        if separator and key in ("vendor_id", "model name", "cpu family", "model", "stepping", "microcode", "flags", "Features", "CPU implementer", "CPU architecture", "CPU part", "CPU revision"):
            fields.setdefault(key, set()).add(value.strip())
    demand(fields, "CPU identity unavailable")
    return {"system": platform.system(), "architecture": platform.machine(), "kernel": platform.release(),
            "cpu": {key: sorted(value) for key, value in fields.items()}}, raw


def streams(text):
    decoder, values = json.JSONDecoder(), []
    while text.strip():
        text = text.lstrip()
        value, end = decoder.raw_decode(text)
        values.append(value)
        text = text[end:]
    return values


def serializer_mode(packages):
    expected = {SONIC: ("sonic.go", "compat.go"), SONIC + "/ast": ("api.go", "api_compat.go")}
    result = {}
    demand(len(packages) == 2, "serializer package inventory incomplete")
    for package in packages:
        name = package.get("ImportPath")
        demand(name in expected and name not in result and not package.get("Error"), "unexpected serializer package")
        module = package.get("Module", {})
        demand(not module.get("Replace"), "serializer replacement requires separate review")
        demand(all(module.get(key) == value for key, value in SONIC_IDENTITY.items()), "serializer module identity requires separate review")
        files = package.get("GoFiles", [])
        native, fallback = expected[name]
        demand((native in files) != (fallback in files), "unrecognized serializer implementation selection")
        result[name] = {"mode": "native" if native in files else "encoding/json-fallback", "goFiles": sorted(files),
                        "module": module}
    return result


def listing_roots(text):
    pending, roots = [], set()
    status = re.compile(r"ok\s+(\S+)\s+(?:[0-9]+(?:[.][0-9]+)?s|\(cached\))(?:\s+\[no tests to run\])?")
    for raw in text.splitlines():
        line = raw.strip()
        if line.startswith("Benchmark"):
            demand(re.fullmatch(r"Benchmark[A-Za-z0-9_]+", line), "invalid benchmark listing")
            pending.append(line)
        elif match := status.fullmatch(line):
            for name in pending:
                key = (match[1], name)
                demand(key not in roots, "duplicate benchmark root")
                roots.add(key)
            pending = []
        else:
            demand(line in ("", "PASS") or re.fullmatch(r"\?\s+\S+\s+\[no test files\]", line), "unsupported listing diagnostic")
    demand(roots and not pending, "incomplete benchmark listing")
    return roots


def round_schedule(expected):
    """Equal rank and three first-side turns each; immutable seed, not attempt."""
    seed = hashlib.sha256((expected["base"] + ":" + expected["head"]).encode()).digest()[0]
    first = ("base", "candidate") if seed % 2 == 0 else ("candidate", "base")
    return [first if number % 2 == 0 else first[::-1] for number in range(ROUND_COUNT)]


def measurement_series(text, roots):
    """Validate one exact sample per series in this individual invocation.
    The unchanged workflow AWK verifies the complete six-sample exports again.
    """
    demand(text.endswith("\n"), "incomplete round output")
    keys = ["goos", "goarch", "pkg", "cpu"]
    fields, series, observed, packages = {}, set(), set(), set()
    number = re.compile(r"[0-9]+(?:[.][0-9]+)?(?:[eE][+-]?[0-9]+)?")
    ok = re.compile(r"ok\s+(\S+)\s+(?:[0-9]+(?:[.][0-9]+)?s|\(cached\))(?:\s+\[no tests to run\])?")
    pending = False
    passed = False
    def complete_config():
        return list(fields) == keys or (list(fields) == keys[:3] and fields["goos"] == "linux" and fields["goarch"] == "arm64")
    for raw in text.splitlines():
        line = raw.strip()
        demand(not any(ord(c) < 32 and c != "\t" for c in raw), "round output contains control characters")
        if match := re.fullmatch(r"(goos|goarch|pkg|cpu): (.+)", line):
            key, value = match.groups()
            if key == "goos":
                demand(not fields, "prior benchmark package did not complete")
                pending = False
                passed = False
            demand(len(fields) < len(keys) and key == keys[len(fields)], "missing or out-of-order round configuration")
            fields[key] = value
        elif line.startswith("Benchmark"):
            demand(complete_config() and not passed, "missing round configuration or sample after PASS")
            parts = line.split()
            demand(len(parts) >= 8 and len(parts) % 2 == 0 and re.fullmatch(r"[0-9]+", parts[1]) and 0 < int(parts[1]), "invalid round measurement")
            name = parts[0]
            root = re.sub(r"-[0-9]+$", "", name).split("/", 1)[0]
            root_key = (fields["pkg"], root)
            demand(root_key in roots, "unexpected round benchmark root")
            observed.add(root_key)
            units = set()
            for value, unit in zip(parts[2::2], parts[3::2]):
                demand(number.fullmatch(value) and math.isfinite(float(value)) and unit not in units, "invalid or duplicate round measurement")
                demand(unit != "ns/op" or float(value) > 0, "zero round time measurement")
                units.add(unit)
                key = (fields["goos"], fields["goarch"], fields["pkg"], fields.get("cpu", ""), name, unit)
                demand(key not in series, "duplicate sample in one round")
                series.add(key)
            demand({"ns/op", "B/op", "allocs/op"} <= units, "missing round memory/time measurements")
            pending = True
        elif line == "PASS":
            demand(not passed, "duplicate round PASS")
            passed = True
        elif match := ok.fullmatch(line):
            pkg = match[1]
            demand(pkg not in packages, "duplicate package result in one round")
            packages.add(pkg)
            if fields:
                demand(pending and passed and pkg == fields["pkg"], "round benchmark package did not pass")
                fields = {}
            pending = False
            passed = False
        else:
            demand(line == "" or (not fields and re.fullmatch(r"\?\s+\S+\s+\[no test files\]", line)), "unsupported round diagnostic")
    demand(not fields and not pending and not passed and observed == set(roots) and series, "incomplete or unexpected round coverage")
    return series


def validate_rounds(expected, rounds):
    wanted = [(number, side) for number, order in enumerate(round_schedule(expected), 1) for side in order]
    demand(len(rounds) == len(wanted), "missing or extra measurement rounds")
    previous = 0
    common = rounds[0]["series"]
    demand(common, "empty round series")
    for record, identity in zip(rounds, wanted):
        demand((record["round"], record["side"]) == identity, "round order or identity drift")
        start, end = record["startedMonotonicNs"], record["endedMonotonicNs"]
        demand(type(start) is int and type(end) is int and 0 < start and previous <= start < end, "round measurement time overlap or reversal")
        demand(record["series"] == common, "round series configuration or coverage changed")
        previous = end


def read_round(side_output, name, roots):
    receipt_file = side_output / (name + ".receipt.json")
    receipt_bytes = receipt_file.read_bytes()
    receipt = json.loads(receipt_bytes)
    demand(receipt.get("command") == BENCHMARK and receipt.get("complete") is True and receipt.get("ownedProcessGroupEmpty") is True and type(receipt.get("exitCode")) is int and receipt["exitCode"] == 0, "round command incomplete or changed")
    raw = {}
    for suffix in (".stdout", ".stderr"):
        file = name + suffix
        raw[file] = (side_output / file).read_bytes()
    demand(receipt.get("files") == {file: digest(value) for file, value in raw.items()} and
           receipt.get("fileSizes") == {file: len(value) for file, value in raw.items()}, "round receipt file identity mismatch")
    demand(not raw[name + ".stderr"], "round diagnostics require review")
    stdout = raw[name + ".stdout"]
    return stdout, {"startedMonotonicNs": receipt["startedMonotonicNs"],
                    "endedMonotonicNs": receipt["endedMonotonicNs"],
                    "series": [list(key) for key in sorted(measurement_series(stdout.decode("utf-8"), roots))],
                    "receiptSHA256": digest(receipt_bytes), "stdoutSHA256": digest(stdout),
                    "stdoutBytes": len(stdout)}


def validate_pair(sides):
    base, candidate = sides["base"], sides["candidate"]
    demand(base["host"] == candidate["host"], "host/CPU identity mismatch")
    demand(base["compiler"] == candidate["compiler"], "compiler mismatch")
    demand(base["goEnv"] == candidate["goEnv"], "compiler/flags/OS/architecture mismatch")
    demand(base["goEnv"].get("GOVERSION") == "go1.27.2", "compiler differs from pinned workflow")
    demand(base["goEnv"].get("GOFLAGS") == "-mod=readonly" and base["goEnv"].get("GOWORK") == "off", "unreviewed build flags")
    demand(set(base["serializer"]) == {SONIC, SONIC + "/ast"} == set(candidate["serializer"]), "missing serializer evidence")
    for name in base["serializer"]:
        demand(base["serializer"][name]["mode"] == candidate["serializer"][name]["mode"], "serializer mode mismatch")
    demand(base["roots"] == candidate["roots"], "base/candidate benchmark listings differ")
    for side in sides.values():
        demand(side["complete"] is True, "incomplete measurement")
        demand(not side["listingStderr"] and not side["measurementStderr"], "raw benchmark diagnostics require review")


def phase(command, directory, environment, output, name, seconds):
    stdout, stderr = output / (name + ".stdout"), output / (name + ".stderr")
    started = time.time()
    receipt = {"command": command, "timeoutSeconds": seconds, "startedUnix": started,
               "startedMonotonicNs": time.monotonic_ns(), "complete": False}
    try:
        with stdout.open("xb") as out, stderr.open("xb") as err:
            process = subprocess.Popen(command, cwd=directory, env=environment, stdout=out, stderr=err, start_new_session=True)
            try:
                status = process.wait(timeout=seconds)
            except subprocess.TimeoutExpired:
                os.killpg(process.pid, signal.SIGTERM)
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    os.killpg(process.pid, signal.SIGKILL)
                    process.wait()
                raise ValueError("phase timed out: " + name)
        receipt["exitCode"] = status
        demand(status == 0, "phase failed: " + name)
        # start_new_session gave this phase its own group. Signal zero is an
        # observation only, not a kill; refuse any known/unknown retained group.
        # Detached descendants can escape this observation; it is not a
        # complete process-tree or malicious-code isolation claim.
        try:
            os.killpg(process.pid, 0)
        except ProcessLookupError:
            receipt["ownedProcessGroupEmpty"] = True
        except OSError as error:
            raise ValueError("phase process-group quiescence unknown: " + name) from error
        else:
            raise ValueError("phase process group still exists: " + name)
        receipt["complete"] = True
        return stdout.read_text(encoding="utf-8")
    finally:
        receipt["endedUnix"] = time.time()
        receipt["endedMonotonicNs"] = time.monotonic_ns()
        receipt["fileSizes"] = {file.name: file.stat().st_size for file in (stdout, stderr) if file.exists()}
        receipt["files"] = {file.name: digest(file.read_bytes()) for file in (stdout, stderr) if file.exists()}
        save_json(output / (name + ".receipt.json"), receipt)


def expected_cache_root(environment, expected):
    temp = Path(environment["RUNNER_TEMP"])
    demand(temp.is_absolute(), "runner temp must be absolute")
    try:
        demand(temp.is_dir() and not temp.is_symlink() and temp.resolve(strict=True) == temp,
               "runner temp path is not canonical")
    except OSError as error:
        raise ValueError("runner temp identity unavailable") from error
    return temp / ("benchmark-pair-" + expected["run_id"] + "-" + expected["run_attempt"])


def cache_identity(cache):
    """Cooperating same-job cache custody, not a sandbox against hostile code."""
    paths = [cache.parent, cache]
    for side in ("base", "candidate"):
        root = cache / side
        paths.extend([root, *(root / leaf for leaf in ("build", "modules", "gopath"))])
    identities = {}
    seen = set()
    for path in paths:
        try:
            demand(path.is_dir() and not path.is_symlink() and path.resolve(strict=True) == path,
                   "cache directory missing or noncanonical")
            info = path.stat()
        except OSError as error:
            raise ValueError("cache identity unavailable") from error
        key = (info.st_dev, info.st_ino)
        demand(key not in seen, "cache directories alias")
        seen.add(key)
        identities[str(path.relative_to(cache.parent))] = list(key)
    return identities


def verify_cache(environment, expected, receipt):
    cache = expected_cache_root(environment, expected)
    demand(receipt.get("cacheRoot") == str(cache), "prepared cache root differs from exact run identity")
    demand(receipt.get("cacheIdentity") == cache_identity(cache), "prepared cache directory identity changed")
    return cache


def prepare(workspace, environment):
    expected = expected_identity(environment)
    directories = {side: workspace / side for side in ("base", "candidate")}
    demand(all(path.is_dir() and not path.is_symlink() for path in directories.values()), "invalid checkout directory")
    for path in directories.values():
        demand((path / "ui").is_dir() and (path / "ui").resolve().is_relative_to(path.resolve()), "UI directory escapes checkout")
        source_clean(path)
    identities = {side: commit_identity(path) for side, path in directories.items()}
    bind(expected, identities["base"], identities["candidate"])
    identities["head"] = commit_identity(directories["candidate"], expected["head"])
    demand(identities["head"]["sha"] == expected["head"], "head object identity mismatch")
    output = workspace / "benchmark-pair"
    output.mkdir()  # Refuse prior results: neither measurements nor receipts are cached.
    cache = expected_cache_root(environment, expected)
    demand(not cache.exists() and not cache.is_symlink(), "cache root must be new and absolute")
    cache.mkdir()
    receipt = {"expected": expected, "identities": identities, "cacheRoot": str(cache), "inputs": {},
               "collectorSHA256": digest((directories["candidate"] / "scripts/benchmark-pair.py").read_bytes()),
               "workflowSHA256": digest((directories["candidate"] / ".github/workflows/benchmark.yml").read_bytes())}
    for side, directory in directories.items():
        (output / side).mkdir()
        (cache / side).mkdir()
        for leaf in ("build", "modules", "gopath"):
            (cache / side / leaf).mkdir()
        receipt["inputs"][side] = input_hashes(directory)
        for name in INPUTS:
            target = output / side / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes((directory / name).read_bytes())
    receipt["cacheIdentity"] = cache_identity(cache)
    save_json(output / "prepared.json", receipt)


def measure(workspace, environment):
    output = workspace / "benchmark-pair"
    receipt = read_json(output / "prepared.json")
    expected = expected_identity(environment)
    demand(receipt["expected"] == expected, "run metadata drift")
    cache_root = verify_cache(environment, expected, receipt)
    identities = {side: commit_identity(workspace / side) for side in ("base", "candidate")}
    bind(expected, identities["base"], identities["candidate"])
    identities["head"] = commit_identity(workspace / "candidate", expected["head"])
    demand(identities == receipt["identities"], "checkout identity changed after preparation")
    demand(digest((workspace / "candidate/scripts/benchmark-pair.py").read_bytes()) == receipt["collectorSHA256"], "collector changed after preparation")
    demand(digest((workspace / "candidate/.github/workflows/benchmark.yml").read_bytes()) == receipt["workflowSHA256"], "workflow changed after preparation")
    sides, environments = {}, {}
    for side in ("base", "candidate"):
        directory, side_output = workspace / side, output / side
        source_clean(directory)
        demand(input_hashes(directory) == receipt["inputs"][side], "module or UI lockfile changed")
        verify_cache(environment, expected, receipt)
        cache = cache_root / side
        env = dict(environment, GOWORK="off", GOENV="off", GOTOOLCHAIN="local", GOFLAGS="-mod=readonly", LC_ALL="C",
                   GOCACHE=str(cache / "build"), GOMODCACHE=str(cache / "modules"), GOPATH=str(cache / "gopath"))
        environments[side] = env
        before, raw = host_identity()
        (side_output / "cpu-before.txt").write_bytes(raw)
        compiler = phase(["go", "version"], directory, env, side_output, "compiler", 30).strip()
        config = json.loads(phase(["go", "env", "-json", *GO_ENV], directory, env, side_output, "go-env", 30))
        demand(config.get("GOVERSION") == "go1.27.2", "compiler differs from pinned workflow")
        config["GOMAXPROCS_environment"] = environment.get("GOMAXPROCS", "")
        phase(["go", "mod", "download", "-json"], directory, env, side_output, "module-download", 600)
        phase(["go", "mod", "verify"], directory, env, side_output, "module-verify", 120)
        phase(["go", "mod", "graph"], directory, env, side_output, "module-graph", 120)
        modules = streams(phase(["go", "list", "-m", "-json", "all"], directory, env, side_output, "module-list", 120))
        module_graph_bound(modules, directory)
        selection = streams(phase(["go", "list", "-json", SONIC, SONIC + "/ast"], directory, env, side_output, "serializer", 120))
        mode = serializer_mode(selection)
        listing = phase(LISTING, directory, env, side_output, "listing", 600)
        after, raw = host_identity()
        (side_output / "cpu-prewarm-after.txt").write_bytes(raw)
        demand(before == after, "host identity changed during prewarm")
        verify_cache(environment, expected, receipt)
        source_clean(directory)
        demand(commit_identity(directory) == identities[side], "commit identity changed during prewarm")
        demand(input_hashes(directory) == receipt["inputs"][side], "module or lockfile changed during prewarm")
        sides[side] = {"host": before, "compiler": compiler, "goEnv": config, "serializer": mode,
                       "roots": sorted(listing_roots(listing)), "complete": False, "sourceCleanBeforeAndAfter": True,
                       "listingStderr": (side_output / "listing.stderr").stat().st_size}
    demand(sides["base"]["host"] == sides["candidate"]["host"] and
           sides["base"]["roots"] == sides["candidate"]["roots"], "paired prewarm identity or coverage differs")
    demand(not any(data["listingStderr"] for data in sides.values()), "raw listing diagnostics require review")
    # Each side's listing invocation has completed before any timed benchmark.
    rounds = []
    for number, order in enumerate(round_schedule(expected), 1):
        for side in order:
            directory, side_output = workspace / side, output / side
            name = f"measurement-round-{number:02d}"
            verify_cache(environment, expected, receipt)
            source_clean(directory)
            demand(commit_identity(directory) == identities[side] and input_hashes(directory) == receipt["inputs"][side],
                   "source or input changed before measurement round")
            before, raw = host_identity()
            demand(before == sides[side]["host"], "host identity changed before round")
            (side_output / (name + ".cpu-before.txt")).write_bytes(raw)
            phase(BENCHMARK, directory, environments[side], side_output, name, 1860)
            after, raw = host_identity()
            (side_output / (name + ".cpu-after.txt")).write_bytes(raw)
            demand(before == after, "host identity changed during round")
            verify_cache(environment, expected, receipt)
            source_clean(directory)
            demand(commit_identity(directory) == identities[side] and input_hashes(directory) == receipt["inputs"][side],
                   "source or input changed after measurement round")
            _, record = read_round(side_output, name, sides[side]["roots"])
            record.update(round=number, side=side, identity=identities[side], cacheRoot=str(cache_root / side))
            rounds.append(record)
    validate_rounds(expected, rounds)
    verify_cache(environment, expected, receipt)
    for side in ("base", "candidate"):
        side_output = output / side
        selected = [record for record in rounds if record["side"] == side]
        aggregate = bytearray()
        for record in selected:
            name = f'measurement-round-{record["round"]:02d}'
            raw, current = read_round(side_output, name, sides[side]["roots"])
            demand(all(record[key] == value for key, value in current.items()), "round receipt changed before aggregation")
            aggregate.extend(raw)
        (side_output / "measurement.stdout").write_bytes(aggregate)
        (side_output / "measurement.stderr").write_bytes(b"")
        # This is an aggregate receipt, explicitly not a single process invocation.
        save_json(side_output / "measurement.receipt.json", {"complete": True, "kind": "ordered-round-aggregate",
                  "rounds": [record["receiptSHA256"] for record in selected],
                  "files": {"measurement.stdout": digest(aggregate), "measurement.stderr": digest(b"")},
                  "fileSizes": {"measurement.stdout": len(aggregate), "measurement.stderr": 0}})
        after, raw = host_identity()
        demand(after == sides[side]["host"], "host identity changed before aggregate export")
        (side_output / "cpu-after.txt").write_bytes(raw)
        sides[side].update(complete=True, measurementStderr=0)
        save_json(side_output / "summary.json", sides[side])

    validate_pair(sides)
    verify_cache(environment, expected, receipt)
    exports = {"benchmark-list.txt": output / "candidate/listing.stdout",
               "benchmark-results.txt": output / "candidate/measurement.stdout",
               "baseline-bench.txt": output / "base/measurement.stdout"}
    for name, source in exports.items():
        with (workspace / name).open("xb") as target:
            target.write(source.read_bytes())
    save_json(output / "pair.json", {"status": "inputs-complete-not-performance-verdict", "expected": expected,
                                    "identities": identities, "sides": sides, "rounds": rounds,
                                    "methodology": "balanced-pairs-v1",
                                    "processGroupEvidence": "leader wait and signal-zero group absence; detached descendants not covered",
                                    "cacheIdentity": receipt["cacheIdentity"],
                                    "exports": {name: digest(source.read_bytes()) for name, source in exports.items()}})


def main():
    workspace = Path(__file__).resolve().parents[2]
    demand(len(sys.argv) == 2 and sys.argv[1] in ("prepare", "measure"), "expected prepare or measure")
    try:
        {"prepare": prepare, "measure": measure}[sys.argv[1]](workspace, dict(os.environ))
    except Exception as error:
        output = workspace / "benchmark-pair"
        if output.is_dir():
            save_json(output / "failure.json", {"status": "unassessed", "error": str(error)})
        raise


if __name__ == "__main__":
    main()
