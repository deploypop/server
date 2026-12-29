"""Local operator console, pinned to a private disposable Lima workspace."""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import time
from bundle import MANIFEST, ROLES, digest, require, run
from supervisor import Supervisor, save

from topology import Topology, LEGACY


def checked(name):
    require(re.fullmatch("[A-Za-z0-9_-]{1,48}",name), "invalid version")
    return name


def sign(path, key):
    require(key.is_file() and not key.stat().st_mode & 0o077, "private approval key required")
    run("openssl","pkeyutl","-sign","-rawin","-inkey",key,"-in",path,"-out",path.parent/"signature")


def reference(folder):
    return dict(name=folder.name,digest=digest(folder/MANIFEST))


class Fleet:
    architecture = "aarch64"

    def __init__(self, home):
        self.home = home.resolve()
        require((self.home/"disposable").read_text().strip()=="isolated-fleet" and
                not self.home.stat().st_mode & 0o077, "private rehearsal workspace required")
        self.nodes = json.loads((self.home/"nodes.json").read_text())
        layout = self.home/"layout.json"
        self.legacy = not layout.exists()
        self.topology = Topology(LEGACY if self.legacy else json.loads(layout.read_text()))
        require(set(self.nodes)==set(self.topology.layout) and len(set(self.nodes.values()))==len(self.nodes),
                "one inventory item per guest")

    def ssh(self,node,command):
        name = checked(self.nodes[node])
        config = self.home/"l"/name/"ssh.config"
        require("Hostname 127.0.0.1" in config.read_text(), "loopback only")
        return ["ssh","-F",str(config),"-o","ConnectTimeout=5","lima-"+name,
                "cd /opt/test && test \"$(cat disposable)\" = isolated-vm && sudo "+command]

    def rpc(self,node,op,**data):
        if op in ("start","stop","snapshot","migrate"):
            seq = self.home/"seq"
            data["seq"] = max(time.time_ns(), int(seq.read_text())+1 if seq.exists() else 1)
            save(seq,data["seq"])
            data["deadline"] = time.time()+45
        raw = json.dumps(dict(data,node=node,op=op,roles=self.topology.layout[node])).encode()
        result = subprocess.run(self.ssh(node,"python3 -B node.py"),input=raw,stdout=subprocess.PIPE,
                                timeout=5400 if op=="prepare" else 240)
        require(result.returncode==0,node+" "+op+" failed")
        return json.loads(result.stdout.splitlines()[-1])

    def send(self,node,path):
        # Only reviewed regular files, under a fixed directory; never unpack remote archives on the controller.
        rel = path.relative_to(self.home)
        require(rel.parts[0] in ("sources","bundles") and checked(rel.parts[1]), "invalid destination")
        with subprocess.Popen(["tar","-C",self.home,"-cf","-",str(rel)],env=dict(os.environ,COPYFILE_DISABLE="1"),
                              stdout=subprocess.PIPE) as tar:
            subprocess.run(self.ssh(node,"tar xf -"),stdin=tar.stdout,check=True,timeout=180)
            require(tar.wait()==0,"incomplete transfer")

    def receive(self,name):
        path = self.home/"bundles"/checked(name)
        path.mkdir(mode=0o700)
        for item in (*ROLES,MANIFEST):
            with (path/item).open("xb") as out:
                subprocess.run(self.ssh(self.topology.builder,"cat bundles/"+name+"/"+item),stdout=out,check=True,timeout=180)
            if item in ("publisher","build-agent","migrate","prewarm","invite"):
                (path/item).chmod(0o500)
        return path

    def config(self):
        cfg = {n:self.rpc(n,"config") for n in self.topology.order}
        if not self.legacy:
            cfg = dict(roles=self.topology.layout,config=cfg)
        else:
            require(cfg["manage"][0]==cfg["build"][0] and cfg["manage"][1]==cfg["run"][0], "config mismatch")
        return hashlib.sha256(json.dumps(cfg,sort_keys=True).encode()).hexdigest()

    def approved_layout(self,folder,plan):
        actual=self.config()
        if plan["config"]==actual:
            return True
        # Adding/removing hosts changes the signed inventory. A separate
        # approval must name the exact release AND new operator inventory.
        path=self.home/"layouts"/digest(folder/MANIFEST)/actual
        if self.legacy or not (path/"signature").is_file():
            return False
        run("openssl","pkeyutl","-verify","-rawin","-pubin","-inkey",self.home/"platform.pub",
            "-in",path/"inventory","-sigfile",path/"signature")
        return json.loads((path/"inventory").read_bytes())==dict(release=reference(folder),config=actual)

    def history(self):
        return self.rpc(self.topology.api,"history")

    def idle(self):
        self.rpc(self.topology.api,"idle")

    def inventory(self):
        return dict(database=self.rpc(self.topology.api,"inventory"),bindings=self.rpc(self.topology.gateway,"bindings"),config=self.config())

    def preload(self,folder,plan):
        require(self.approved_layout(folder,plan) and plan["version"]==folder.name, "configuration drift")
        for n in self.topology.order:
            if not self.rpc(n,"cached",release=reference(folder)):
                self.send(n,folder)
            self.rpc(n,"preload",release=reference(folder))

    def stop(self):
        # A missing stop acknowledgement always blocks promotion.
        for node in reversed(self.topology.order):
            self.rpc(node,"stop")

    def start(self,folder,plan):
        epoch = secrets.token_hex(32)
        for batch in self.topology.batches():
            for node in batch:
                self.rpc(node,"start",release=reference(folder),epoch=epoch)
                self.rpc(node,"check",release=reference(folder))

    def check(self,folder,plan):
        require(self.approved_layout(folder,plan),"configuration changed")
        for n in self.topology.order:
            self.rpc(n,"check",release=reference(folder))
        for n in self.topology.members("api"):
            self.rpc(n,"routes")
        for n in self.topology.members("gateway"):
            self.rpc(n,"bindings")

    def canary(self):
        self.rpc(self.topology.api,"canary")

    def snapshot(self,generation,target,rollback):
        receipt = self.rpc(self.topology.api,"snapshot",generation=generation,release=reference(target[0]),
                           rollback=reference(rollback[0]) if rollback else None)
        dest = self.home/f"baseline-{generation}.dump"
        with dest.open("wb") as stream:
            subprocess.run(self.ssh(self.topology.api,f"cat backup-{generation}.dump"),stdout=stream,check=True)
        require(digest(dest)==receipt, "snapshot transfer failed")

    def migrate(self,folder,plan):
        self.rpc(self.topology.api,"migrate",release=reference(folder))

    def dispatch(self,prior,target):
        folder,plan = target
        req = json.loads((self.home/"requests"/folder.name).read_bytes())
        require(plan["builder"]==prior[1]["roles"]["build-agent"]["sha256"] and req["Config"]==self.config(),
                "unexpected build origin")
        packet = {"Request":req}
        for key,item in (("Manifest",MANIFEST),("Signature","signature")):
            packet[key]=base64.b64encode((folder/item).read_bytes()).decode()
        received = self.rpc(self.topology.publisher,"dispatch",release=reference(prior[0]),packet=packet)
        require(received==digest(folder/MANIFEST),"dispatch rejected")
        print("publisher",prior[0].name,"authorized",received,flush=True)


class Console(Supervisor):
    def prepare(self,name):
        checked(name)
        with self.lock():
            s=self.state
            require(s["active"] and not s["pending"] and not s.get("maintenance"),"no active parent")
            self.host.check(*self.load(s["active"]))
            src=self.home/"sources"/name
            request=dict(Parent=s["active"]["digest"],Generation=s["generation"]+1,Version=name,
                         Config=self.host.config(),Sources={r:digest(src/(r+".zip")) for r in ROLES})
            require(self.host.rpc(self.host.topology.api,"plan",request=request)==request,"plan rejected")
            path=self.home/"requests"/name
            require(not path.exists() and not (self.home/"bundles"/name).exists(),"already selected")
            save(path,request)
            self.note("selected-"+name)
        self.host.send(self.host.topology.builder,src)
        result=self.host.rpc(self.host.topology.builder,"prepare",release=s["active"],request=request)
        folder=self.host.receive(name)
        require(result==digest(folder/MANIFEST),"build receipt mismatch")
        with self.lock():
            require(self.state["active"]==s["active"] and self.state["generation"]==s["generation"],"obsolete build")
            self.note("prepared-"+name)
        print(result)

    def layout(self,name,key=None,expected=None):
        with self.lock():
            ref,target=self.resolve(name)
            s=self.state
            require(not self.host.legacy and not s["pending"] and not s.get("maintenance")
                    and ref in (s["active"],s["previous"]), "unavailable release")
            self.host.idle()
            actual=self.host.config()
            path=self.home/"layouts"/ref["digest"]/actual
            doc=path/"inventory"
            receipt=dict(release=ref,config=actual)
            if not key:
                path.mkdir(mode=0o700,parents=True,exist_ok=True)
                require(not (path/"signature").exists(),"already approved")
                save(doc,receipt)
                print(digest(doc))
                return
            require(expected==digest(doc) and json.loads(doc.read_bytes())==receipt,"changed layout")
            sign(doc,key)
            self.host.preload(*target)

    def reviewed(self,name):
        path=self.home/"reviews"/checked(name)
        run("openssl","pkeyutl","-verify","-rawin","-pubin","-inkey",self.home/"platform.pub",
            "-in",path/"inventory","-sigfile",path/"signature")
        record=json.loads((path/"inventory").read_bytes())
        require(record["release"]==self.resolve(name)[0],"wrong baseline")
        return record["inventory"]


def main():
    parser=argparse.ArgumentParser()
    parser.add_argument("action",choices="status layout inspect approve adopt prepare apply rollback check recover watch".split())
    parser.add_argument("name",nargs="?")
    parser.add_argument("--key",type=Path)
    parser.add_argument("--digest")
    args=parser.parse_args()
    h=Fleet(Path.cwd())
    c=Console(h.home,h)
    op,name=args.action,args.name
    if op in ("inspect","approve","adopt","prepare","apply"):
        checked(name)
    if op=="status":
        for file in ("deployment.json","events.jsonl"):
            if (h.home/file).exists():
                print((h.home/file).read_text())
    elif op=="layout":
        c.layout(checked(name),args.key,args.digest)
    elif op=="inspect":
        with c.lock():
            ref,target=c.resolve(name)
            h.idle()
            h.check(*target)
            review=h.home/"reviews"/name
            review.mkdir(mode=0o700,exist_ok=True)
            require(not (review/"signature").exists(),"already approved")
            save(review/"inventory",dict(release=ref,inventory=h.inventory()))
            print(digest(review/"inventory"))
    elif op=="approve":
        review=h.home/"reviews"/name/"inventory"
        doc=review if review.exists() else h.home/"bundles"/name/MANIFEST
        require(args.key and digest(doc)==args.digest,"review exact digest first")
        sign(doc,args.key)
        if doc!=review:
            ref,target=c.resolve(name)
            h.preload(*target)
        print("approved",name,args.digest)
    elif op=="adopt":
        c.adopt(name,c.reviewed(name))
    elif op=="watch":
        while True:
            try:
                c.tick()
            except Exception as exc:
                print("watch",type(exc).__name__,flush=True)
            time.sleep(4)
    elif op in ("prepare","apply"):
        getattr(c,op)(name)
    else:
        with c.lock():
            if op=="check":
                h.check(*c.load(c.state["active"]))
            else:
                c.recover(op=="rollback")


if __name__=="__main__":
    main()
