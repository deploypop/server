"""Poll pinned disposable guests. Keep database credentials on the administrator."""
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import re
import subprocess
import time
from fleet import Fleet, require


def available(capacity, cpus, load, mem_kib, disk_kib):
    # Conservative headroom. Running services keep their reservations.
    require(capacity > 0 and cpus > 0 and load >= 0, "invalid resource sample")
    return min(capacity, max(0, int(cpus-load)), max(0, (mem_kib-262144)//393216),
               max(0, (disk_kib-1048576)//524288))


def report():
    from local_host import LocalHost, HOME, docker
    LocalHost()
    mem = re.search(r"^MemAvailable:\s+(\d+) kB",Path("/proc/meminfo").read_text(),re.M)
    disk = os.statvfs(HOME)
    require(docker("info","-f","{{.Swarm.LocalNodeState}}")=="active", "inactive swarm")
    print(json.dumps(dict(name=(HOME/"node").read_text().strip(),
                          swarm=docker("info","-f","{{.Swarm.NodeID}}"),cpus=os.cpu_count(),
                          load=os.getloadavg()[0],mem_kib=int(mem[1]),
                          disk_kib=disk.f_bavail*disk.f_frsize//1024)))


def poll(h,member):
    name=member["Name"]
    key=h.home/"identities"/(name+".json")
    require(not key.is_symlink() and not key.stat().st_mode & 0o077,"private identities required")
    ident=json.loads(key.read_bytes())
    require(ident["Name"]==name,"identity mismatch")
    data=json.loads(subprocess.check_output(h.ssh(name,"python3 -B pulse.py report"),timeout=6))
    require(data.pop("name")==name,"unexpected guest")
    swarm=data.pop("swarm")
    require(not member["Swarm"] or member["Swarm"]==swarm,"worker changed")
    free=available(member["Capacity"],**data)
    subprocess.run([h.home/"fleet","heartbeat","-name",name,"-seq",str(time.time_ns()),"-free",str(free)],
                   input=json.dumps(ident["Key"]).encode(),check=True,timeout=5)


def watch():
    with ThreadPoolExecutor(max_workers=16) as pool:
        while True:
            h=Fleet(Path.cwd())
            try:
                nodes=json.loads(subprocess.check_output([h.home/"fleet","nodes"],timeout=5))
                pending={m["Name"]:pool.submit(poll,h,m) for m in nodes or []
                         if m["State"] in ("active","draining") and m["Name"] in h.nodes}
                for name,job in pending.items():
                    try:
                        job.result()
                    except Exception:
                        print("missed heartbeat",name,flush=True)
            except subprocess.SubprocessError:
                print("control store unavailable",flush=True)
            time.sleep(3)


if __name__=="__main__":
    import sys
    if sys.argv[1:]==["report"]:
        report()
    else:
        watch()
