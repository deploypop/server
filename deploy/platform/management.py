"""Fenced, single-witness PostgreSQL failover for isolated Lima guests."""
import json
import os
import re
import subprocess
import time
from pathlib import Path
from bundle import require
from supervisor import save
from fleet import Console
from live_fleet import LiveFleet


def lsn(value):
    require(re.fullmatch('[0-9A-F]{1,8}/[0-9A-F]{1,8}',value), 'invalid WAL position')
    hi,lo=value.split('/')
    return (int(hi,16)<<32)+int(lo,16)


def candidate(witness, observed, stopped):
    require(stopped, 'power fencing not proven')
    require(witness['system']==observed['system'] and witness['timeline']==observed['timeline'],
            'wrong replication lineage')
    require(observed['replica'] and lsn(observed['replayed'])>=lsn(witness['floor'])
            and lsn(observed['replayed'])==lsn(observed['received']), 'incomplete standby replay')


def other(peer):
    require(peer in ('manage','spare'), 'unknown primary')
    return 'manage' if peer=='spare' else 'spare'


class Recovery:
    def __init__(self,home):
        self.h=LiveFleet(home)
        self.c=Console(self.h.home,self.h)
        self.path=self.h.home/'failover.json'
        self.vm=self.h.home/'l'
        require(Path(os.environ['LIMA_HOME']).resolve()==self.vm and
                self.h.home.parent==Path('/tmp').resolve() and self.h.home.name.startswith('dpha.'),
                'isolated Lima directory required')

    def sql(self,peer,query):
        directory='pgsock' if peer=='spare' or (self.h.home/'manage.rebuilt').exists() else 'dbsock'
        cmd=f'psql -XAtq -v ON_ERROR_STOP=1 -U test -h /opt/test/state/{directory} postgres'
        args=self.h.on(peer).ssh('manage',cmd)
        return subprocess.check_output(args,input=query.encode(),timeout=8).decode().strip()

    def observe(self,peer):
        row=self.sql(peer,"""SELECT system_identifier,timeline_id,pg_is_in_recovery(),
            pg_last_wal_replay_lsn(),pg_last_wal_receive_lsn()
            FROM pg_control_system(),pg_control_checkpoint()""").split('|')
        return dict(system=row[0],timeline=row[1],replica=row[2]=='t',replayed=row[3],received=row[4])

    def stopped(self,peer,pid):
        other(peer)
        status=subprocess.check_output(['limactl','list','--format','{{.Name}} {{.Status}}',peer],
                                       timeout=10,text=True).strip()
        if status!=peer+' Stopped':
            return False
        try:
            os.kill(pid,0)
        except ProcessLookupError:
            return True
        return False

    def identity(self,peer):
        return int((self.vm/peer/'vz.pid').read_text())

    def arm(self):
        with self.c.lock():
            s=self.c.state
            r=self.h.refresh()
            primary=r['primary']
            peer=other(primary)
            self.h.require_free_peer()
            require(not self.path.exists() and r['primary']==r['front'] and
                    not s['pending'] and s['active']==r['release'] and s.get('live'), 'not ready')
            target=self.c.load(s['active'])
            self.h.check(*target)
            standby=self.h.preload_peer(peer,target[0])
            standby.rpc('manage','check',release=s['active'],shared_source=True)
            row=self.sql(primary,"""SELECT system_identifier,timeline_id,pg_current_wal_flush_lsn()
                FROM pg_control_system(),pg_control_checkpoint()
                WHERE NOT pg_is_in_recovery() AND current_setting('synchronous_commit')='remote_apply'
                AND current_setting('synchronous_standby_names')='FIRST 1 (peer)'
                AND (SELECT count(*) FROM pg_stat_replication WHERE state='streaming'
                AND sync_state='sync' AND application_name='peer')=1""").split('|')
            require(len(row)==3,'synchronous peer unavailable')
            pid=self.identity(primary)
            require(pid>1,'bad VM identity')
            w=dict(system=row[0],timeline=row[1],floor=row[2],pid=pid,route=r,
                   phase='armed',generation=s['generation'])
            if prior:=s.get('replication'):
                require(prior['system']==w['system'] and prior['timeline']==w['timeline']
                        and lsn(w['floor'])>=lsn(prior['floor']),'stale primary')
            for _ in range(50):
                observed=self.observe(peer)
                require(observed['replica'] and observed['system']==w['system'] and
                        observed['timeline']==w['timeline'], 'wrong standby')
                if lsn(observed['replayed'])>=lsn(w['floor']):
                    break
                time.sleep(.2)
            else:
                raise RuntimeError('not caught up')
            save(self.path,w)
            print('synchronous checkpoint recorded',flush=True)

    def checkpoint(self):
        # Advance the independently recorded floor after an acknowledged write.
        with self.c.lock():
            w=json.loads(self.path.read_bytes())
            require(w['phase']=='armed' and w['route']==self.h.refresh(), 'witness changed')
            primary=w['route']['primary']
            peer=other(primary)
            pos=self.sql(primary,"""SELECT pg_current_wal_flush_lsn()
               WHERE current_setting('synchronous_commit')='remote_apply'
               AND current_setting('synchronous_standby_names')='FIRST 1 (peer)'
               AND EXISTS (SELECT FROM pg_stat_replication WHERE sync_state='sync'
               AND state='streaming' AND application_name='peer')""")
            require(lsn(pos)>=lsn(w['floor']),'WAL regressed')
            for _ in range(50):
                state=self.observe(peer)
                if state['replica'] and state['system']==w['system'] and state['timeline']==w['timeline'] and lsn(state['replayed'])>=lsn(pos):
                    w['floor']=pos
                    save(self.path,w)
                    return
                time.sleep(.2)
            raise RuntimeError('write not replicated')

    def watch(self,seconds=240):
        # Only a confirmed hypervisor stop can trigger this watcher. A timeout,
        # failed probe or lost SSH channel never supplies power fencing.
        deadline=time.monotonic()+seconds
        w=json.loads(self.path.read_bytes())
        require(w['phase']=='armed','not armed')
        print('watching local hypervisor',flush=True)
        primary=w['route']['primary']
        while time.monotonic()<deadline:
            if self.stopped(primary,w['pid']):
                self.promote(w)
                return
            time.sleep(.5)
        raise TimeoutError('management host has not been fenced')

    def promote(self,expected=None):
        with self.c.lock():
            s=self.c.state
            w=json.loads(self.path.read_bytes())
            if expected is not None:
                require(all(w[k]==expected[k] for k in ('pid','route','generation','timeline','system')), 'obsolete watcher')
            r=w['route']
            primary=r['primary']
            peer=other(primary)
            new=dict(r,primary=peer,front=peer)
            require(s['generation']==w['generation'] and not s['pending'] and s['active']==r['release']
                    and self.h.refresh() in (r,new),'changed generation')
            if w['phase']=='verified':
                require(self.h.refresh()==new, 'routing drift')
                return
            require(self.stopped(primary,w['pid']),'power fencing not proven')
            target=self.c.load(s['active'])
            self.h.preload_peer(peer,target[0])
            if w['phase']=='armed':
                observed=self.observe(peer)
                candidate(w,observed,self.stopped(primary,w['pid']))
                w.update(phase='promoting',replayed=observed['replayed'])
                save(self.path,w)
            require(w['phase'] in ('promoting','routed'),'invalid failover state')
            observed=self.observe(peer)
            require(observed['system']==w['system'],'unexpected cluster')
            if observed['replica']:
                require(w['phase']=='promoting','standby regressed')
                candidate(w,observed,self.stopped(primary,w['pid']))
                require(self.sql(peer,'SELECT pg_promote(true,15)')=='t','promotion failed')
            lsn(w['replayed'])
            # A restarted controller must never route to a different timeline
            # just because it has a higher numeric WAL position.
            self.sql(peer,'CHECKPOINT')
            promoted=self.observe(peer)
            require(not promoted['replica'] and promoted['system']==w['system'] and
                    int(promoted['timeline'])==int(w['timeline'])+1,'unexpected promotion timeline')
            require(self.stopped(primary,w['pid']) and self.sql(peer,"""SELECT NOT pg_is_in_recovery()
                AND pg_current_wal_flush_lsn()>='%s'::pg_lsn"""%w['replayed'])=='t','not writable')
            save(self.h.route,new)
            w.update(phase='routed')
            save(self.path,w)
            print('standby promoted and routed',flush=True)
            self.h.refresh()
            end=time.monotonic()+40
            while True:
                try:
                    self.h.check(*target)
                    break
                except (RuntimeError,subprocess.SubprocessError):
                    if time.monotonic()>end:raise
                    time.sleep(.5)
            w.update(phase='verified')
            save(self.path,w)
            self.c.note('promoted')

    def complete_rejoin(self):
        with self.c.lock():
            w=json.loads(self.path.read_bytes())
            old=w['route']['primary']
            primary=other(old)
            r=self.h.refresh()
            state=self.c.state
            require(w['phase']=='verified' and not state['pending'] and
                    state['active']==r['release'] and state['generation']==w['generation'] and
                    r==dict(w['route'],front=primary,primary=primary),'unexpected rejoin')
            current=self.observe(primary)
            replica=self.observe(old)
            require(not current['replica'] and current['system']==w['system'] and
                    int(current['timeline'])==int(w['timeline'])+1,'primary changed')
            floor=self.sql(primary,'''SELECT pg_current_wal_flush_lsn()
                WHERE current_setting('synchronous_commit')='remote_apply'
                AND current_setting('synchronous_standby_names')='FIRST 1 (peer)'
                AND EXISTS (SELECT FROM pg_stat_replication WHERE sync_state='sync'
                AND state='streaming' AND application_name='peer')''')
            require(lsn(floor)>=lsn(w['replayed']),'WAL regressed')
            for _ in range(50):
                replica=self.observe(old)
                if replica['replica'] and replica['system']==current['system'] and replica['timeline']==current['timeline'] and lsn(replica['replayed'])>=lsn(floor):
                    break
                time.sleep(.2)
            else:raise RuntimeError('rejoin not caught up')
            require(self.sql(old,'show transaction_read_only')=='on','old host writable')
            target=self.c.load(state['active'])
            self.h.check(*target)
            self.h.preload_peer(old,target[0]).rpc('manage','check',release=state['active'],shared_source=True)
            receipt=dict(primary=primary,timeline=current['timeline'],system=current['system'],floor=floor)
            state['replication']=receipt
            self.c.note('rejoined')
            archive=self.path.with_name('failover-'+current['timeline']+'.json')
            require(not archive.exists(),'duplicate rejoin')
            self.path.rename(archive)
