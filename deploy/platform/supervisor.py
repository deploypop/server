"""Operator release state machine. All paths and actions belong to the operator."""
import argparse
from contextlib import contextmanager
import fcntl
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time
from bundle import MANIFEST, check_manifest, compatible_sources, digest, package, require

EMPTY = "0" * 64


def save(path, obj):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        f.write(json.dumps(obj, sort_keys=True).encode())
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, path)
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


class Supervisor:
    def __init__(self, home, host):
        self.home, self.host = home, host
        self.path = home / "deployment.json"

    @contextmanager
    def lock(self):
        with (self.home / "controller.lock").open("a") as guard:
            fcntl.flock(guard, fcntl.LOCK_EX)
            self.state = (json.loads(self.path.read_bytes()) if self.path.exists() else
                          dict(active=None, previous=None, pending=None, generation=0))
            require(not self.state.get("live") or getattr(self.host, "live_switch", False),
                    "live management adapter required")
            yield

    def note(self, phase):
        self.state["phase"] = phase
        self.state["time"] = time.time()
        save(self.path, self.state)
        with (self.home / "events.jsonl").open("a") as stream:
            print(json.dumps(self.state), file=stream, flush=True)
            os.fsync(stream.fileno())
        print(phase, "generation", self.state["generation"], flush=True)

    def load(self, ref):
        require(ref and re.fullmatch("[a-zA-Z0-9_-]{1,64}", ref["name"]), "invalid release")
        folder = self.home / "bundles" / ref["name"]
        plan = check_manifest(folder, self.home / "platform.pub")
        require(digest(folder / MANIFEST) == ref["digest"], "release changed")
        require(plan["architecture"] == getattr(self.host, "architecture", os.uname().machine), "architecture mismatch")
        return folder, plan

    def resolve(self, name):
        require(re.fullmatch("[a-zA-Z0-9_-]{1,64}", name), "invalid bundle name")
        ref = dict(name=name, digest=digest(self.home / "bundles" / name / MANIFEST))
        return ref, self.load(ref)

    def adopt(self, name, expected):
        """Attach only to an independently reviewed live installation, never initialize it."""
        with self.lock():
            s = self.state
            ref, target = self.resolve(name)
            plan = target[1]
            require(not s["pending"] and not s.get("maintenance"), "recovery required")
            if s["active"]:
                require(s.get("baseline") == dict(release=ref, inventory=expected)
                        and s["active"] == ref, "conflicting adoption")
                self.host.check(*target)
                return
            require(not s["generation"] and plan["generation"] == 1 and plan["parent"] == EMPTY
                    and "recovery_for" not in plan, "invalid baseline")
            require(plan["history"] and self.host.history() == plan["history"], "baseline schema mismatch")
            self.host.idle()
            self.host.preload(*target)
            self.host.check(*target)
            require(self.host.inventory() == expected, "inventory conflict")
            if getattr(self.host, "remote", None):
                self.host.snapshot(1, target, None)
                require(self.host.inventory() == expected, "changed during rehearsal")
            s.update(pending=dict(prior=ref, rollback=ref, target=ref, adoption=True))
            self.note("attaching")
            self.host.stop()
            try:
                self.host.idle()
                require(self.host.inventory() == expected, "inventory changed during freeze")
                self.host.snapshot(1, target, None)
            finally:
                self.host.start(*target)
            self.host.check(*target)
            require(self.host.inventory() == expected, "inventory changed during adoption")
            s.update(active=ref, pending=None, generation=1, baseline=dict(release=ref, inventory=expected))
            self.note("adopted")

    def prepare(self, name):
        require(re.fullmatch("[a-zA-Z0-9_-]{1,48}", name), "invalid release name")
        with self.lock():
            s = self.state
            require(s["active"] and not s["pending"] and not s.get("maintenance"), "no healthy parent")
            active, prior = self.load(s["active"])
            self.host.check(active, prior)
            folder = self.home / "bundles" / name
            source = self.home / "sources" / name
            builder = self.host.builder(active, prior) if hasattr(self.host, "builder") else active / "build-agent"
            args = (s["generation"] + 1, s["active"]["digest"])
            env = self.host.build_env()
            options = self.host.package_options() if hasattr(self.host, "package_options") else {}
        # Building can take minutes. Watchdog and recovery must not wait for it.
        # Parent digest and generation are rechecked by apply under the lock.
        candidate = package(builder, source, folder, *args, env=env, **options)
        if prior["history"] != candidate["history"]:
            previous = self.home / "sources" / s["active"]["name"]
            rescue = name + "-rescue"
            old_src = self.home / "sources" / rescue
            old_src.mkdir(mode=0o700)
            compatible_sources(previous, prior, source, old_src)
            package(builder, old_src, folder.with_name(rescue), *args, env=env,
                    recovery=(folder, candidate), **options,
                    preserve=(active, prior) if options.get("native") else None)

    def apply(self, name, compatible=None):
        with self.lock():
            s = self.state
            require(not s["pending"] and not s.get("maintenance"), "recovery required")
            ref, target = self.resolve(name)
            old = s["active"]
            require(old or not getattr(self.host, "adoption_required", False), "adopt existing installation first")
            plan = target[1]
            require("website_only" not in plan, "website-only release requires dedicated switch")
            parent = old["digest"] if old else EMPTY
            require(plan["parent"] == parent and plan["generation"] == s["generation"] + 1,
                    "stale or unrelated release")
            history = self.host.history()
            rollback = old
            if old:
                prior = self.load(old)
                require(prior[1]["history"] == history, "unexpected schema")
                self.host.preload(*prior)
                self.host.check(*prior)
            else:
                require(not history, "bootstrap requires empty schema")
            require(plan["history"][:len(history)] == history, "migration history rewritten")
            if old and getattr(self.host, "live_switch", False):
                require(history == plan["history"], "live release requires identical migration history")
            if old and history != plan["history"]:
                require(compatible, "signed compatible rollback required")
                rollback, rescue = self.resolve(compatible)
                back = rescue[1]
                require(back["history"] == plan["history"] and back["parent"] == parent and
                        back["generation"] == plan["generation"] and rollback != ref and
                        back.get("recovery_for") == ref["digest"], "wrong recovery build")
                if hasattr(self.host, "validate_rescue"):
                    self.host.validate_rescue(prior, target, rescue)
                self.host.preload(*rescue)
            else:
                require(not compatible, "unexpected recovery build")
            require("recovery_for" not in plan, "recovery-only bundle")
            if old and hasattr(self.host, "dispatch"):
                self.host.dispatch(prior, target)
            self.host.preload(*target)
            self.host.idle()
            if getattr(self.host, "remote", None):
                self.host.snapshot(plan["generation"], target, self.load(rollback))
                self.host.idle()
                self.host.check(*prior)
            s["pending"] = dict(target=ref, prior=old, rollback=rollback)
            s["generation"] = plan["generation"]
            if old and getattr(self.host, "live_switch", False):
                # Both sides must be safe to use against the same live database.
                s["live"] = True
                s["pending"]["live"] = True
                self.note("staging")
                try:
                    self.host.snapshot(s["generation"], target, prior)
                    self.host.stage(prior, target)
                    require(self.host.history() == history, "schema changed while staging")
                    self.host.idle()
                    self.note("switching")
                    self.host.cutover(prior, target)
                    self.note("checking")
                    self.host.check(*target)
                    self.host.canary()
                    self.host.check(*target)
                except Exception:
                    self.note("rejected")
                    self.recover()
                    raise
                s.update(active=ref, previous=old, pending=None, maintenance=False)
                self.note("committed")
                return
            self.note("freezing")
            try:
                self.host.stop()
                self.host.idle()
                self.note("snapshot")
                self.host.snapshot(s["generation"], target, self.load(rollback) if rollback else None)
                self.note("migrating")
                self.host.migrate(*target)
                require(self.host.history() == plan["history"], "migration mismatch")
                self.note("starting")
                self.host.start(*target)
                self.note("checking")
                self.host.check(*target)
                self.host.canary()
                self.host.check(*target)
            except Exception:
                self.note("rejected")
                self.recover()
                raise
            s.update(active=ref, previous=rollback, pending=None, maintenance=False)
            self.note("committed")

    def recover(self, previous=False):
        # Always reconcile with the live schema. Never overwrite committed data.
        s = self.state
        require(s.get("phase") not in ("sealing", "sealed"),
                "cold backup is fenced")
        pending = s["pending"]
        require(not pending or not pending.get("website_only"), "use the managed website recovery path")
        if (pending and pending.get("live")) or (getattr(self.host, "live_switch", False)
                and not pending and s["active"]):
            require(getattr(self.host, "live_switch", False), "live recovery adapter required")
            require(not previous or (not pending and s["previous"]), "no previous release")
            ref = s["previous"] if previous else s["active"]
            if pending:
                require(pending["prior"] == ref, "inconsistent recovery target")
            target = self.load(ref)
            require(target[1]["history"] == self.host.history(), "unsafe live recovery")
            self.host.preload(*target)
            self.note("reconciling")
            self.host.restore_live(target)
            self.host.check(*target)
            s.update(active=ref, pending=None, maintenance=False)
            if previous:
                s["previous"] = None
            self.note("restored")
            return
        if previous:
            require(not pending and s["previous"], "no previous release")
            require(self.load(s["previous"])[1]["history"] == self.host.history(), "incompatible previous release")
            self.host.idle()
        try:
            if pending:
                options = [pending["prior"], pending["rollback"]]
            elif previous:
                options = [s["previous"]]
            else:
                options = [s["active"], s["previous"]]
            history = self.host.history()
            for ref in options:
                if not ref:
                    continue
                try:
                    release = self.load(ref)
                    if release[1]["history"] != history:
                        continue
                    self.host.preload(*release)
                except (RuntimeError, OSError, ValueError, subprocess.SubprocessError):
                    continue
                self.note("recovering")
                self.host.stop()
                try:
                    self.host.start(*release)
                    self.host.check(*release)
                except Exception:
                    continue
                if pending and pending.get("adoption"):
                    # A failed attach restores the original service but grants
                    # no update rights. A fresh inventory is still required.
                    s.update(pending=None, maintenance=False)
                    self.note("unmanaged")
                    return
                if ref != s["active"]:
                    s["previous"] = None
                s.update(active=ref, pending=None, maintenance=False)
                self.note("restored")
                return
            raise RuntimeError("no verified compatible recovery release")
        except Exception:
            s["maintenance"] = True
            self.note("maintenance")
            self.host.stop()
            raise

    def tick(self):
        with self.lock():
            s = self.state
            if s.get("phase") in ("sealing", "sealed"):
                return
            if not (s["active"] or s["pending"]):
                return
            if s.get("maintenance"):
                # Wait for a compatible history and trusted artifacts to return.
                options = ([s["pending"]["prior"], s["pending"]["rollback"]]
                           if s["pending"] else [s["active"], s["previous"]])
                history = self.host.history()
                for ref in options:
                    try:
                        if ref and self.load(ref)[1]["history"] == history:
                            break
                    except (RuntimeError, OSError, ValueError, subprocess.SubprocessError):
                        continue
                else:
                    return
            if not s["pending"] and not s.get("maintenance"):
                try:
                    self.host.check(*self.load(s["active"]))
                    return
                except Exception:
                    pass
            self.recover()


def main():
    from local_host import LocalHost
    parser = argparse.ArgumentParser()
    parser.add_argument("action", choices=["prepare", "apply", "watch", "recover", "rollback", "check"])
    parser.add_argument("name", nargs="?")
    parser.add_argument("--compatible")
    args = parser.parse_args()
    host = LocalHost()
    controller = Supervisor(host.home, host)
    if args.action == "prepare":
        controller.prepare(args.name)
    elif args.action == "apply":
        require(args.name, "release name required")
        controller.apply(args.name, args.compatible)
    elif args.action == "watch":
        while True:
            try:
                controller.tick()
            except Exception as e:
                print("watch error", type(e).__name__, flush=True)
            time.sleep(3)
    else:
        with controller.lock():
            if args.action == "check":
                host.check(*controller.load(controller.state["active"]))
            else:
                controller.recover(args.action == "rollback")


if __name__ == "__main__":
    main()
