import json
from unittest import TestCase
import test_supervisor
from supervisor import Supervisor


class Adoption(TestCase):
    def setUp(self):
        self.fixture = test_supervisor.TestSwitch()
        self.fixture.setUp()
        self.addCleanup(self.fixture.doCleanups)
        self.c = self.fixture.c
        self.host = self.c.host
        self.c.path.unlink()
        self.review = {"user": "one", "volume": "bound"}
        self.host.inventory = lambda: self.review

    def test_adopt_twice_and_reject_other_baseline(self):
        self.c.adopt("one",self.review)
        count = self.host.stops
        self.c.adopt("one",self.review)
        self.assertEqual(self.host.stops,count)
        with self.assertRaisesRegex(RuntimeError,"conflicting"):
            self.c.adopt("one",{})
        with self.assertRaisesRegex(RuntimeError,"conflicting"):
            self.c.adopt("two",self.review)

    def test_bootstrap_is_still_empty_only(self):
        with self.assertRaisesRegex(RuntimeError,"empty schema"):
            self.c.apply("one")

    def test_drift_and_busy_never_write(self):
        stops = self.host.stops
        with self.assertRaisesRegex(RuntimeError,"inventory conflict"):
            self.c.adopt("one",{})
        self.host.busy = True
        with self.assertRaisesRegex(RuntimeError,"busy"):
            self.c.adopt("one",self.review)
        self.assertFalse(self.c.path.exists())
        self.assertEqual(stops,self.host.stops)

    def test_changed_while_stopping(self):
        reviews = iter([self.review, {}])
        self.host.inventory = lambda: next(reviews)
        with self.assertRaisesRegex(RuntimeError,"during freeze"):
            self.c.adopt("one",self.review)
        Supervisor(self.c.home,self.host).tick()
        self.assertIsNone(json.loads(self.c.path.read_bytes())["active"])
        self.assertEqual(self.host.live,"one")

    def test_sealed_does_not_restart(self):
        self.c.adopt("one",self.review)
        with self.c.lock():
            self.c.state["maintenance"]=True
            self.c.note("sealed")
        self.host.stop()
        self.c.tick()
        self.assertIsNone(self.host.live)
        with self.c.lock(), self.assertRaisesRegex(RuntimeError,"fenced"):
            self.c.recover()


class Placement(TestCase):
    def test_shared_host_and_multiple_workers(self):
        from topology import Topology, DAEMONS, LEGACY
        self.assertEqual(Topology(LEGACY).order, ["manage","run","build"])
        self.assertEqual(Topology({"one":list(DAEMONS)}).order, ["one"])
        layout={"primary":["api","website","gateway","publisher"],"second":["publisher","build-agent"]}
        layout.update({f"worker-{i}":["worker","build-agent"] for i in range(62)})
        topo=Topology(layout)
        batches=list(topo.batches(3))
        self.assertEqual(len(batches),22)
        self.assertEqual(batches[0][0],"primary")
        self.assertEqual(set(sum(batches,[])),set(layout))
        self.assertEqual(len(sum(batches,[])),64)

    def test_invalid_layout(self):
        from topology import Topology, LEGACY
        for layout in ({}, {"one":["api"]}, dict(LEGACY,bad=["root"]),
                       dict(LEGACY,bad=["worker","worker"]), dict(LEGACY,**{"../node":["worker"]})):
            with self.assertRaises(RuntimeError):
                Topology(layout)

    def test_failed_batch_blocks_next_host(self):
        from topology import Topology,LEGACY
        from fleet import Fleet
        from unittest.mock import patch
        h=object.__new__(Fleet)
        h.topology=Topology(LEGACY)
        started=[]
        def rpc(node,op,**kw):
            if op=="start": started.append(node)
            if op=="check" and node=="run":raise RuntimeError("not ready")
        h.rpc=rpc
        with patch("fleet.reference",return_value={}),self.assertRaisesRegex(RuntimeError,"not ready"):
            h.start(None,{})
        self.assertEqual(started,["manage","run"])

    def test_new_inventory_needs_a_separate_signature(self):
        import tempfile
        from pathlib import Path
        from fleet import Fleet, sign, reference, run
        from supervisor import save
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            h=object.__new__(Fleet)
            h.legacy=False
            h.home=root
            h.config=lambda:"a"*64
            release=root/"A"
            release.mkdir()
            (release/"manifest.json").write_text("{}")
            ref=reference(release)
            plan={"config":"b"*64}
            self.assertFalse(h.approved_layout(release,plan))
            path=root/"layouts"/ref["digest"]/h.config()
            path.mkdir(parents=True)
            key=root/"approval"
            run("openssl","genpkey","-algorithm","ED25519","-out",key)
            run("openssl","pkey","-in",key,"-pubout","-out",root/"platform.pub")
            save(path/"inventory",dict(release=ref,config=h.config()))
            sign(path/"inventory",key)
            self.assertTrue(h.approved_layout(release,plan))
            h.config=lambda:"c"*64
            self.assertFalse(h.approved_layout(release,plan))

    def test_capacity(self):
        from pulse import available
        self.assertEqual(available(2,8,1,8<<20,16<<20),2)
        self.assertEqual(available(8,8,7.8,8<<20,16<<20),0)
        self.assertEqual(available(8,8,1,256<<10,16<<20),0)
        self.assertEqual(available(8,8,1,8<<20,1<<20),0)


class ReplicaGroups(TestCase):
    def test_arbitrary_role_counts_and_warm_slot(self):
        from topology import Topology, DAEMONS
        for size in (1,2,3,7,15,64):
            layout={f"node-{i}":list(DAEMONS) for i in range(size)}
            t=Topology(layout)
            for role in DAEMONS:
                self.assertEqual(set(t.members(role)),set(layout))
            plan=list(t.rolling())
            self.assertEqual(len(plan),size)
            self.assertTrue(all(bool(warm)==(size==1) for _,warm in plan))
            self.assertTrue(list(t.rolling(t.order[1:]))[0][1])

    def test_pool_connect_only_failover(self):
        import asyncio
        from live_edge import destinations,connect_any
        calls=[]
        async def dial(node):
            calls.append(node)
            if node!="c.tenant":raise ConnectionRefusedError()
            return 1,2
        r=dict(primary="b",pools=dict(tenant=["a","b","c"]))
        self.assertEqual(asyncio.run(connect_any(destinations(r,"tenant"),1,dial)),("c.tenant",1,2))
        self.assertEqual(calls,["b.tenant","c.tenant"])
        self.assertEqual(destinations(r,"db"),["b.db"])
