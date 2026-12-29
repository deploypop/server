import unittest
from unittest.mock import Mock, patch
from live_fleet import LiveFleet
import test_supervisor
from management import candidate, lsn
from live_edge import target


class LiveSwitch(unittest.TestCase):
    def setUp(self):
        fixture=test_supervisor.TestSwitch()
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        self.c=fixture.c
        self.host=fixture.host
        self.host.live_switch=True
        self.host.stage=Mock()
        self.host.cutover=lambda prior,new:setattr(self.host,'live',new[0].name)
        self.host.restore_live=lambda old:setattr(self.host,'live',old[0].name)
        self.stops=self.host.stops

    def test_no_stop(self):
        self.c.apply('two')
        self.assertEqual(self.host.stops,self.stops)
        self.assertEqual(self.host.live,'two')
        self.host.stage.assert_called_once()
        with self.c.lock():
            self.c.recover(True)
        self.assertEqual(self.host.live,'one')
        self.assertEqual(self.host.stops,self.stops)

    def test_no_hot_schema_upgrade(self):
        self.c.host.live_switch=True
        first=self.c.resolve('one')[0]
        test_supervisor.TestSwitch.release(self,'other',2,first['digest'],['a','b'])
        with self.assertRaisesRegex(RuntimeError,'identical'):
            self.c.apply('other')
        self.assertEqual(self.host.stops,self.stops)
        self.host.stage.assert_not_called()

    @property
    def home(self):
        return self.c.home

    def test_failed_candidate(self):
        self.host.fault='canary'
        with self.assertRaisesRegex(RuntimeError,'bad canary'):
            self.c.apply('two')
        self.assertEqual(self.host.live,'one')
        self.assertEqual(self.host.stops,self.stops)

    def test_lost_supervisor_after_switch(self):
        def crash(prior,new):
            self.host.live='two'
            raise KeyboardInterrupt()
        self.host.cutover=crash
        with self.assertRaises(KeyboardInterrupt):
            self.c.apply('two')
        self.c.tick()
        self.assertEqual(self.host.live,'one')
        self.assertEqual(self.host.stops,self.stops)
        with self.c.lock():
            self.assertIsNone(self.c.state['pending'])

    def test_stale_lineage_and_partition(self):
        w=dict(system='1',timeline='1',floor='A/FFF')
        obs=dict(system='1',timeline='1',replica=True,replayed='B/0',received='B/0')
        self.assertGreater(lsn('B/0'),lsn('A/FFF'))
        candidate(w,obs,True)
        with self.assertRaises(RuntimeError):candidate(w,obs,False)
        for bad in [dict(system='2'),dict(timeline='2'),dict(replica=False),
                    dict(received='B/1'),dict(replayed='A/1',received='A/1')]:
            with self.assertRaises(RuntimeError):candidate(w,dict(obs,**bad),True)

    def test_independent_database(self):
        r=dict(front='spare',primary='manage',gateway='green')
        self.assertEqual(target(r,'api'),'spare.api')
        self.assertEqual(target(r,'db'),'manage.db')
        self.assertEqual(target(r,'tenant'),'green')

    def test_reserved_management_peer(self):
        host = object.__new__(LiveFleet)
        host.home = self.home
        host.refresh = Mock(return_value=dict(primary='manage'))
        with patch('live_fleet.Fleet.dispatch') as dispatch:
            host.dispatch('prior','target')
            dispatch.assert_called_once_with('prior','target')
        (self.home/'failover.json').touch()
        with self.assertRaisesRegex(RuntimeError,'reserved'):
            host.dispatch(None,None)
        with self.assertRaisesRegex(RuntimeError,'reserved'):
            host.warm('spare',None)
        (self.home/'failover.json').unlink()
        host.refresh.return_value = dict(primary='spare')
        with self.assertRaisesRegex(RuntimeError,'reserved'):
            host.require_free_peer()

    def test_stale_zero_cannot_prove_drain(self):
        host = object.__new__(LiveFleet)
        host.home = self.home
        (self.home/'connections').write_text('{}')
        with patch('live_fleet.time.sleep') as wait, patch('live_fleet.time.monotonic',side_effect=[0,1,76]):
            with self.assertRaisesRegex(RuntimeError,'still open'):
                host.drained('manage')
            wait.assert_called_once()

    def test_drain_waits_for_all_old_routes(self):
        host = object.__new__(LiveFleet)
        host.home = self.home
        counts = self.home/'connections'
        counts.write_text('{}')
        updates = iter(['{"manage.api":1}', '{"blue":1}', '{"spare.api":1}'])
        def update(_):
            import os
            stamp = counts.stat().st_mtime_ns
            counts.write_text(next(updates))
            os.utime(counts,ns=(stamp,stamp+1_000_000))
        with patch('live_fleet.time.sleep', side_effect=update) as wait, patch('live_fleet.time.time',return_value=counts.stat().st_mtime+1):
            host.drained('manage','blue')
            self.assertEqual(wait.call_count,3)

class EdgeProcess(unittest.TestCase):
    def test_kill_listener_and_route_new_connections(self):
        import os, socket, subprocess, sys, tempfile, json, time
        from pathlib import Path
        with tempfile.TemporaryDirectory(dir='/tmp') as tmp, socket.socket(socket.AF_UNIX) as upstream:
            home=Path(tmp)
            (home/'disposable').write_text('isolated-fleet')
            (home/'traffic.json').write_text(json.dumps(dict(primary='manage',front='spare',gateway='blue')))
            upstream.bind(str(home/'manage.db'))
            upstream.listen()
            upstream.settimeout(3)
            agents=[]
            def start():
                entry=Path(__file__).absolute().parent
                args=[sys.executable,'-B','-c',f"import sys;sys.path.insert(0,{str(entry)!r});from live_edge import *;asyncio.run(serve(Path.cwd(),public=False))"]
                p=subprocess.Popen(args,cwd=tmp,stdout=subprocess.DEVNULL)
                agents.append(p)
                return p
            def probe(p):
                for _ in range(150):
                    self.assertIsNone(p.poll())
                    active=home/'edge.active'
                    if active.exists() and active.read_text()==str(p.pid):break
                    time.sleep(.02)
                self.assertEqual(active.read_text(),str(p.pid))
                with socket.socket(socket.AF_UNIX) as c:
                    c.settimeout(3)
                    c.connect(str(home/'db'))
                    c.sendall(b'new')
                    sock,_=upstream.accept()
                    with sock:self.assertEqual(sock.recv(3),b'new')
            try:
                first=start()
                probe(first)
                backup=start()
                probe(first)
                first.kill()
                first.wait(timeout=3)
                probe(backup)
            finally:
                for p in agents:
                    if p.poll() is None:p.terminate()
                    p.wait(timeout=5)
