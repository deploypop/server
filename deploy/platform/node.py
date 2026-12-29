"""Restricted SSH-side adapter for disposable Linux guests."""
from pathlib import Path
import hashlib
import json
import re
import sys
import time
import fcntl
from bundle import MANIFEST, ROLES, check_manifest, digest, package, require, run
from local_host import HOME, STATE, ENV, LocalHost, docker, query
from supervisor import save

from topology import DAEMONS, LEGACY
TABLES = ("users", "workspaces", "workspace_members", "apps", "services", "releases",
          "deployments", "service_storage", "service_databases", "service_imports",
          "custom_domains", "jobs", "schema_migrations")


def inventory(query=query):
    # One MVCC snapshot. Omit transient probes and source GC timestamps.
    fields = {"services": "to_jsonb(t)-'observed_at'-'observed_state'-'observed_digest'",
              "releases": "jsonb_build_array(id,service_id,actor_id,ordinal,status,image_digest,source_digest,storage_id,database_id)"}
    pieces = []
    tables = TABLES
    if query("SELECT to_regclass('deploypop.fleet_placements')") != "":
        tables += ("fleet_placements","fleet_nodes")
        fields["fleet_nodes"] = "to_jsonb(t)-'seen'-'free_units'-'beat'-'identity_hash'-'ticket'"
    for table in tables:
        expr = fields.get(table, "to_jsonb(t)")
        pieces.append(f"""SELECT '{table}',count(*),encode(sha256(convert_to(coalesce(
          string_agg(x,'' ORDER BY x COLLATE "C"),''),'UTF8')),'hex')
          FROM (SELECT ({expr})::text AS x FROM deploypop.{table} t) q""")
    rows = query(" UNION ALL ".join(pieces))
    result = {k: [int(n), h] for k, n, h in (row.split("|") for row in rows.splitlines())}
    require(all(result[t][0] for t in ("users","apps","services","releases","deployments")), "empty inventory")
    require(query("""SELECT count(*) FROM deploypop.services s
       JOIN deploypop.apps a ON a.id=s.app_id JOIN deploypop.workspaces w ON w.id=a.workspace_id
       LEFT JOIN deploypop.workspace_members m ON m.workspace_id=w.id AND m.user_id=w.personal_owner_id
       WHERE m.user_id IS NULL OR w.id<>s.workspace_id""") == "0", "owner conflict")
    result["database"] = query("select system_identifier from pg_control_system()")
    return result


def bindings(query=query, cluster=None, docker=docker, worker=None, context=None):
    managed = cluster is not None
    cluster = cluster or (HOME/"cluster").read_text().strip()
    node = docker("info", "-f", "{{.Swarm.NodeID}}")
    # Unsupported external instances/imports must be reviewed separately.
    require(query("select (select count(*) from deploypop.service_databases) + "
                  "(select count(*) from deploypop.service_imports)") == "0", "unsupported data binding")
    rows = query("""SELECT s.id,s.cluster_id,s.swarm_service_id,s.network_ref,r.image_digest,
          b.id,b.node_id,b.cluster_id,b.sqlite_file,
          coalesce((d.evidence->>'replicas')::integer,1),to_jsonb(r)->>'workload' FROM deploypop.services s
          JOIN deploypop.deployments d ON d.release_id=s.verified_release_id AND d.service_id=s.id
          JOIN deploypop.apps a ON a.id=s.app_id JOIN deploypop.releases r ON r.id=s.verified_release_id
          LEFT JOIN deploypop.service_storage b ON b.service_id=s.id WHERE a.status='active' ORDER BY s.id""")
    if managed:
        count = query("""SELECT count(*) FROM deploypop.services s JOIN deploypop.apps a ON a.id=s.app_id
            WHERE a.status='active' AND s.verified_release_id IS NOT NULL""")
        require(int(count) == len(rows.splitlines()) > 0, "missing deployment evidence")
    pool = {}
    fleet = None if managed else HOME/"roles.json"
    if fleet and fleet.exists():
        records = query("""SELECT p.service_id,n.swarm_id FROM deploypop.fleet_placements p
            JOIN deploypop.fleet_nodes n ON p.node=n.name WHERE p.destination IS NULL
            AND n.state IN ('active','draining') AND n.seen>clock_timestamp()-interval '20 seconds'""")
        pool = dict(line.split("|") for line in records.splitlines())
    if worker:
        require(re.fullmatch("[a-z0-9]{25}",worker) and worker != node and
                re.fullmatch("[a-zA-Z0-9_-]+", context) and
                docker("--context",context,"info","-f","{{.Swarm.NodeID}}") == worker, "wrong runtime host")
    checks = []
    for line in rows.splitlines():
        sid, cid, service, network, image, storage, owner, storage_cluster, filename, replicas, workload = line.split("|")
        require(cid == cluster and all(re.fullmatch("[a-z0-9]{25}", x) for x in (service,network)), "cluster drift")
        spec = json.loads(docker("service", "inspect", service))[0]["Spec"]
        task = spec["TaskTemplate"]
        nw = json.loads(docker("network", "inspect", network))[0]
        require(spec["Labels"]["io.deploypop.service"] == sid and
                task["ContainerSpec"]["Image"].endswith("@"+image) and
                any(n["Target"] == network for n in task["Networks"]) and nw["Internal"] and nw["Attachable"]
                and nw["Labels"]["io.deploypop.service"] == sid, "binding drift")
        if managed:
            require(nw["Driver"] == "overlay" and int(replicas) == 1, "unsupported placement")
        if worker:
            require(not storage and spec["Mode"]["Replicated"]["Replicas"] == 1 and
                    task["Placement"]["Constraints"] == ["node.id=="+worker], "runtime placement drift")
            tid = docker("service","ps","--no-trunc","--filter","desired-state=running","-q",service)
            require(re.fullmatch("[a-z0-9]{25}",tid) and
                    docker("inspect","--type","task","-f","{{.NodeID}} {{.Status.State}}",tid) ==
                    worker+" running", "unexpected running task")
            mounts = task["ContainerSpec"].get("Mounts", [])
            if mounts:
                volume = "dp-assets-"+sid
                require(len(mounts) == 1 and mounts[0]["Type"] == "volume" and
                        mounts[0]["Source"] == volume and mounts[0]["Target"] == "/dp-assets", "asset drift")
                vol = json.loads(docker("--context",context,"volume","inspect",volume))[0]
                require(vol["Driver"] == "local" and not vol.get("Options") and
                        vol["Labels"]["io.deploypop.service"] == vol["Labels"]["io.deploypop.binding"] == sid,
                        "wrong asset owner")
            checks.append([sid, worker, mounts])
        if fleet and fleet.exists():
            if int(replicas)>1:
                require(workload=="static" and not storage and not task["ContainerSpec"].get("Mounts")
                        and task["Placement"].get("MaxReplicas")==1
                        and task["Placement"]["Constraints"]==["node.labels.deploypop.pool=="+cluster]
                        and spec["Mode"]["Replicated"]["Replicas"] in (0,int(replicas)), "replica drift")
            else:
                require(sid in pool and task["Placement"]["Constraints"]==["node.id=="+pool[sid]],
                        "placement drift")
        if storage:
            name = "dp-data-"+storage
            flags = []
            if owner != node:
                require(fleet and fleet.exists() and pool.get(sid)==owner, "unregistered worker")
                ref = json.loads((STATE/"private/fleet").read_bytes())["Workers"][owner]
                require(re.fullmatch("[A-Za-z0-9_-]+",ref), "invalid worker context")
                flags = ["--context",ref]
            require(docker(*flags,"info","-f","{{.Swarm.NodeID}}")==owner, "wrong volume host")
            vol = json.loads(docker(*flags,"volume","inspect",name))[0]
            require(vol["Driver"]=="local" and not vol.get("Options") and storage_cluster == cluster and vol["Labels"]["io.deploypop.binding"] == storage
                    and vol["Labels"]["io.deploypop.service"] == sid and
                    any(m["Source"] == name and m["Target"] == "/app/data" for m in task["ContainerSpec"]["Mounts"])
                    and (flags or (Path(vol["Mountpoint"])/filename).is_file()), "storage conflict")
            if flags:
                docker(*flags,"run","--pull=never","--rm","--network=none","--read-only","--cap-drop=ALL",
                       "--user=1000:1000","--mount","type=volume,source="+name+",target=/data,readonly,volume-nocopy",
                       "--entrypoint","node","node@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400",
                       "-e","if(!require('fs').lstatSync('/data/'+process.argv[1]).isFile())process.exit(1)",filename)
    if worker:
        rows += json.dumps(checks, sort_keys=True)
    return hashlib.sha256(rows.encode()).hexdigest()


def folder(name):
    require(re.fullmatch("[A-Za-z0-9_-]{1,64}", name), "bad name")
    return HOME/"bundles"/name


def release(ref):
    root = folder(ref["name"])
    plan = check_manifest(root, HOME/"platform.pub")
    require(digest(root/MANIFEST) == ref["digest"], "wrong manifest")
    return root, plan


def execute(host, node, op, data):
    roles = host.containers + host.workers
    if op == "config":
        if (HOME/"roles.json").exists():
            files = set()
            for role,items in {"api":["private/agent","tls/ca","local.mjs"],"build-agent":["private/agent"],
                               "gateway":["tls/ca","tls/key"],"publisher":["private/fleet","tls/ca"]}.items():
                if role in roles:
                    files.update(items)
            if ("gateway" in roles or "api" in roles) and (STATE/"tls/route.pub").exists():
                files.add("tls/route.pub")
            if "gateway" in roles and (STATE/"private/fleet").exists():
                files.add("private/fleet")
            return dict(cluster=(HOME/"cluster").read_text().strip(),files={f:digest(STATE/f) for f in sorted(files)})
        files = {"manage":["private/agent","tls/ca","local.mjs"],"run":["tls/ca","tls/key"],
                 "build":["private/agent"]}[node]
        return [digest(STATE/f) for f in files] + [(HOME/"cluster").read_text().strip()]
    if op == "inventory" and "api" in roles:
        return inventory()
    if op == "bindings" and "gateway" in roles:
        return bindings()
    if op in ("history", "idle", "canary", "routes") and "api" in roles:
        return getattr(host, op)()
    if op == "probe" and "gateway" in roles:
        return host.routes()
    if op == "plan" and "api" in roles:
        return json.loads(run("docker","exec","-i","dp-local-api","/app/server","platform-plan",
                              input=json.dumps(data["request"]).encode(),env=ENV))
    if op == "cached":
        path = folder(data["release"]["name"])
        return (path/"signature").is_file() and (path/MANIFEST).is_file() and digest(path/MANIFEST)==data["release"]["digest"]
    if op == "stop":
        # Invalidate the launch permit before terminating the current holder.
        if host.manage_workers:
            (STATE/"epoch").write_text("revoked")
        host.stop()
        return
    root, plan = release(data["release"])
    if op == "prepare" and "build-agent" in roles:
        req = data["request"]
        src = HOME/"sources"/req["Version"]
        out = folder(req["Version"])
        require(all(digest(src/(r+".zip")) == req["Sources"][r] for r in ROLES), "source drift")
        candidate = package(root/"build-agent", src, out, req["Generation"], req["Parent"], env=host.build_env())
        require(candidate["history"] == plan["history"], "fleet requires same schema")
        candidate.update(version=req["Version"],config=req["Config"])
        save(out/MANIFEST,candidate)
        return digest(out/MANIFEST)
    if op == "dispatch" and "publisher" in roles:
        return run(root/"publisher","platform-dispatch",input=json.dumps(data["packet"]).encode(),env=ENV)
    if op == "snapshot" and "api" in roles:
        back = release(data["rollback"]) if data["rollback"] else None
        host.snapshot(data["generation"], (root,plan), back)
        return digest(HOME/("backup-"+str(data["generation"])+".dump"))
    if op == "migrate" and "api" in roles:
        return host.migrate(root,plan)
    if op == "start":
        epoch = data["epoch"]
        require(re.fullmatch("[0-9a-f]{64}", epoch), "invalid writer epoch")
        if host.manage_workers:
            (STATE/"epoch").write_text(epoch)
        host.extra_env = dict(DEPLOYPOP_WRITER_EPOCH=epoch, DEPLOYPOP_PLATFORM_DIGEST=data["release"]["digest"])
        if (HOME/"roles.json").exists() and "publisher" in roles:
            host.extra_env["DEPLOYPOP_FLEET_CONFIG"]=str(STATE/"private/fleet")
        return host.start(root,plan)
    if op in ("preload","check"):
        return getattr(host,op)(root,plan)
    raise RuntimeError("unknown node action")


def main():
    data = json.load(sys.stdin)
    node = (HOME/"node").read_text().strip()
    path = HOME/"roles.json"
    roles = json.loads(path.read_bytes()) if path.exists() else LEGACY.get(node)
    require(node == data["node"] and roles and roles==data.get("roles",LEGACY.get(node))
            and all(r in DAEMONS for r in roles), "placement mismatch")
    host = LocalHost()
    host.containers=tuple(r for r in roles if r in ("api","website","gateway"))
    host.workers=tuple(r for r in roles if r in ("publisher","build-agent"))
    op = data["op"]
    if "slot" in data:
        require(node == "run" and set(roles) == {"gateway","publisher"} and
                data["slot"] in ("blue","green") and op in ("start","stop","check","probe")
                and data.get("part") in ("gateway","publisher"), "invalid live action")
        if data["slot"] == "green":
            host.gateway, host.gateway_port = "dp-local-green", 14443
        if data["part"] == "gateway":
            host.manage_workers = False
            host.workers = ()
        else:
            host.containers = ()
    if data.get("shared_source"):
        require(node == "manage" and (STATE/"private/source").is_mount()
                and (STATE/"objects").samefile(STATE/"private/source"), "missing shared source")
    with (HOME/"node.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if op in ("start","stop","migrate","snapshot"):
            path = HOME/"operation.json"
            last = json.loads(path.read_bytes())["seq"] if path.exists() else 0
            require(data["seq"] > last and time.time() <= data["deadline"], "expired or duplicate action")
            record = dict(seq=data["seq"], op=op, release=data.get("release"), done=False)
            save(path,record)
            value = execute(host,node,op,data)
            save(path,dict(record,done=True))
        else:
            if op == "prepare":
                # Builds never hold the recovery lock.
                fcntl.flock(lock,fcntl.LOCK_UN)
            value = execute(host,node,op,data)
    print(json.dumps(value))


if __name__ == "__main__":
    main()
