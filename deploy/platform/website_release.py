"""Single-role releases use the existing signed chain and controller lock."""
import hashlib
import json
import shutil
import zipfile
from bundle import MANIFEST, ROLES, build_role, digest, require


def public_content(archive):
    with zipfile.ZipFile(archive) as z:
        page = z.read("public/index.html")
        guide = z.read("public/deploy.md")
        require(b"<head>" in page and guide.strip(), "missing website or agent guide")
        page = page.replace(b"<head>", b'<head><meta name="deploypop-web" content="enabled">', 1)
        return hashlib.sha256(page).hexdigest(), hashlib.sha256(guide).hexdigest()


def ready(state):
    require(state["active"] and not state["pending"] and not state.get("maintenance")
            and state.get("phase") not in ("sealing", "sealed"), "healthy managed parent required")


def prepare(c, name, stream, validate):
    host = c.host
    dest = c.home/"bundles"/name
    sources = c.home/"sources"/name
    with c.lock():
        ready(c.state)
        ref = c.state["active"]
        active, prior = c.load(ref)
        require(not dest.exists() and not sources.exists(), "version exists")
        require("image_id" in prior["roles"]["website"], "upgrade legacy website first")
        host.check(active, prior)
        generation = c.state["generation"] + 1
        builder = host.builder(active, prior)
        config = host.config()
        sources.mkdir(mode=0o700)
    # Build outside the controller lock. A concurrent release invalidates this parent.
    archive = sources/"website.zip"
    data = stream.read((25 << 20) + 1)
    require(0 < len(data) <= 25 << 20, "invalid website archive size")
    archive.write_bytes(data)
    validate(archive, "website")
    homepage, guide = public_content(archive)
    require(digest(archive) != prior["roles"]["website"]["Source"], "unchanged website")
    dest.mkdir(mode=0o700)
    roles = prior["roles"].copy()
    for role in ROLES:
        if role == "website":
            continue
        source = c.home/"sources"/active.name/(role+".zip")
        shutil.copyfile(source, sources/source.name)
        shutil.copy2(active/role, dest/role)
        require(digest(sources/source.name) == roles[role]["Source"]
                and digest(dest/role) == roles[role]["sha256"], "parent changed")
    if host.remote:
        web = host.remote.build(builder, archive, "website", dest/"website")
    else:
        web = build_role(builder, archive, "website", dest/"website", host.build_env(), True)
    require(web["Source"] == digest(archive) and web["sha256"] == digest(dest/"website"),
            "website receipt mismatch")
    roles["website"] = web
    plan = dict(format=1, version=name, generation=generation, parent=ref["digest"],
                architecture=prior["architecture"], builder=builder if host.remote else digest(builder),
                config=config, roles=roles, history=prior["history"], homepage=homepage,
                website_only=dict(guide=guide))
    with c.lock():
        ready(c.state)
        require(c.state["active"] == ref and c.state["generation"] + 1 == generation
                and host.config() == config, "stale website build")
        (dest/MANIFEST).write_text(json.dumps(plan, sort_keys=True, indent=2)+"\n")


def unchanged_platform(old, new):
    require(old["history"] == new["history"] and "recovery_for" not in new
            and old["architecture"] == new["architecture"]
            and all(old["roles"][r] == new["roles"][r] for r in ROLES if r != "website")
            and all("image_id" in p["roles"]["website"] for p in (old, new)),
            "website operation cannot change platform roles or schema")


def recover(c):
    """Caller holds the same lock as a full deployment. Never restart other roles."""
    s, host = c.state, c.host
    pending = s["pending"]
    require(pending and pending.get("website_only") and pending["prior"] == s["active"],
            "invalid website recovery")
    prior = c.load(s["active"])
    require(host.history() == prior[1]["history"], "schema drift during website recovery")
    host.preload(*prior)
    c.note("restoring-website")
    host.replace_website(*prior)
    host.check(*prior)
    host.preflight(*prior)
    s.update(pending=None, maintenance=False)
    c.note("restored")


def switch(c, name, action):
    with c.lock():
        s, host = c.state, c.host
        ready(s)
        old = s["active"]
        prior = c.load(old)
        ref, target = c.resolve(name)
        active, plan = prior[1], target[1]
        unchanged_platform(active, plan)
        rollback = action == "rollback-web"
        if rollback:
            require(s["previous"] == ref and active.get("website_only")
                    and active["parent"] == ref["digest"], "wrong website rollback target")
        else:
            require(action in ("verify-web", "deploy-web") and plan.get("website_only")
                    and plan["parent"] == old["digest"] and plan["generation"] == s["generation"]+1
                    and plan["config"] == host.config() and plan["builder"] == host.builder_digest(prior),
                    "stale or unrelated website")
            homepage, guide = public_content(c.home/"sources"/name/"website.zip")
            require(plan["homepage"] == homepage and plan["website_only"] == {"guide": guide},
                    "website contents differ from review")
        host.preload(*prior)
        host.check(*prior)
        host.preflight(*prior)
        host.preload(*target)
        host.preview_website(*target)
        host.check(*prior)
        if action == "verify-web":
            return
        # The generation is consumed even when a cutover fails. Never replay a candidate.
        s.update(pending=dict(website_only=True, prior=old, target=ref),
                 generation=s["generation"] if rollback else plan["generation"])
        c.note("switching-website")
        try:
            host.replace_website(*target)
            host.check(*target)
            host.preflight(*target)
            host.check(*target)
        except Exception:
            recover(c)
            raise
        s.update(active=ref, previous=None if rollback else old, pending=None, maintenance=False)
        c.note("committed")
