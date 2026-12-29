"""Opt-in operator adapter for two management guests and an independent edge."""
import hashlib
import json
import secrets
import subprocess
import time
from bundle import require, run
from fleet import Fleet, reference, save
from live_edge import selection

PEERS = ("manage", "spare")


class LiveFleet(Fleet):
    live_switch = True

    def __init__(self, home):
        super().__init__(home)
        require(self.legacy and self.nodes == {n:n for n in ('manage','build','run')},
                "requires the dedicated four-guest layout")
        self.route = self.home / "traffic.json"
        self.refresh()

    def refresh(self):
        r = selection(self.route)
        self.nodes['manage'] = r['front']
        return r

    def on(self, name):
        require(name in PEERS, 'unknown host')
        guest = Fleet(self.home)
        guest.nodes['manage'] = name
        return guest

    def inspect_pair(self):
        return {n:self.on(n).config() for n in PEERS}

    def approved(self):
        path = self.home / 'pair'
        run('openssl','pkeyutl','-verify','-rawin','-pubin','-inkey',self.home/'platform.pub',
            '-in',path/'inventory','-sigfile',path/'signature')
        return json.loads((path/'inventory').read_bytes())

    def config(self):
        peer = self.refresh()['front']
        approved = self.approved()
        require(super().config() == approved[peer], 'unapproved management node')
        return approved['manage']

    def preload_peer(self, name, folder):
        guest = self.on(name)
        require(guest.config() == self.approved()[name], 'standby configuration changed')
        ref = reference(folder)
        if not guest.rpc('manage','cached',release=ref):
            guest.send('manage',folder)
        guest.rpc('manage','preload',release=ref,shared_source=True)
        return guest

    def check(self, folder, plan):
        r = self.refresh()
        ref = reference(folder)
        require(self.approved_layout(folder,plan), 'configuration changed')
        self.rpc('manage','check',release=ref,shared_source=True)
        self.rpc('build','check',release=ref)
        for part in ('gateway','publisher'):
            self.rpc('run','check',release=ref,slot=r['gateway'],part=part)
        self.rpc('manage','routes')
        self.rpc('run','bindings')
        page = subprocess.check_output(['curl','-q','--noproxy','*','--max-time','4','-fsS',
                                        'http://127.0.0.1:18080/'])
        require(hashlib.sha256(page).hexdigest() == plan['homepage'], 'wrong external homepage')

    def drained(self, peer, gateway=None):
        keys = [peer+'.site',peer+'.api']
        if gateway:
            keys.append(gateway)
        counts = self.home/'connections'
        # A pre-switch zero can be stale even if it is only milliseconds old.
        # Require a new atomic report from the edge after checking the route.
        prior = counts.stat().st_mtime_ns
        end = time.monotonic()+75
        while time.monotonic() < end:
            time.sleep(.3)
            stamp = counts.stat()
            require(0 <= time.time()-stamp.st_mtime < 2, 'edge not reporting')
            if stamp.st_mtime_ns <= prior:
                continue
            if not any(json.loads(counts.read_bytes()).get(k) for k in keys):
                return
        raise RuntimeError('connections still open')

    def require_free_peer(self):
        state = self.home/'deployment.json'
        record = json.loads(state.read_bytes()) if state.exists() else {}
        expected = record.get('replication',{}).get('primary','manage')
        require(not (self.home/'failover.json').exists() and self.refresh()['primary']==expected,
                'management pair reserved for failover or awaiting reconfiguration')

    def dispatch(self, prior, target):
        self.require_free_peer()
        return super().dispatch(prior,target)

    def warm(self, name, folder):
        self.require_free_peer()
        require(name != self.refresh()['front'], 'cannot replace live API')
        guest = self.preload_peer(name,folder)
        self.drained(name)
        guest.rpc('manage','stop')
        guest.rpc('manage','start',release=reference(folder),epoch=secrets.token_hex(32),shared_source=True)
        guest.rpc('manage','check',release=reference(folder),shared_source=True)

    def stage(self, prior, target):
        r = self.refresh()
        peer = next(n for n in PEERS if n != r['front'])
        slot = 'green' if r['gateway']=='blue' else 'blue'
        self.warm(peer,target[0])
        self.drained(peer,slot)
        args = dict(slot=slot,part='gateway')
        self.rpc('run','stop',**args)
        self.rpc('run','start',release=reference(target[0]),epoch=secrets.token_hex(32),**args)
        self.rpc('run','check',release=reference(target[0]),**args)
        self.rpc('run','probe',slot=slot,part='gateway')
        self.before = r
        self.after = dict(r,front=peer,gateway=slot,release=reference(target[0]))
        print('candidate ready',peer,slot,flush=True)

    def workers(self, route, folder):
        ref = reference(folder)
        # Only one publisher at a time. A lost stop acknowledgement aborts launch.
        for node,opts in [('run',dict(slot=route['gateway'],part='publisher')),('build',{})]:
            self.rpc(node,'stop',**opts)
            self.rpc(node,'start',release=ref,epoch=secrets.token_hex(32),**opts)
            self.rpc(node,'check',release=ref,**opts)

    def cutover(self, prior, target):
        require(self.refresh()==self.before and self.after['release']==reference(target[0]), 'stale cutover')
        save(self.route,self.after)
        self.refresh()
        self.workers(self.after,target[0])

    def restore_live(self, target):
        r = self.refresh()
        if r.get('release') != reference(target[0]):
            self.stage(None,target)
            self.cutover(None,target)
            return
        try:
            self.check(*target)
        except RuntimeError:
            self.workers(r,target[0])
