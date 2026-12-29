"""Loopback-only lab ingress. One durable selection, no cached HTTP responses."""
import asyncio
import fcntl
import json
import os
from pathlib import Path
from bundle import require
from topology import NODE

def selection(path):
    doc=json.loads(path.read_bytes())
    if 'pools' in doc:
        pools=doc['pools']
        require(isinstance(pools,dict) and set(pools)=={'api','site','tenant','queue','route'},
                'incomplete ingress pools')
        require(isinstance(doc.get('primary'),str) and NODE.fullmatch(doc['primary']), 'invalid primary')
        for pool in pools.values():
            require(isinstance(pool,list) and pool and all(isinstance(n,str) and NODE.fullmatch(n) for n in pool)
                    and len(pool)==len(set(pool)), 'invalid endpoints')
    else:
        require(doc['front'] in ('manage','spare') and doc['gateway'] in ('blue','green')
                and doc['primary'] in ('manage','spare'), 'invalid routing decision')
    return doc


def destinations(route,kind):
    if kind in ('db','primary'):
        return [route['primary']+'.db']
    if 'pools' in route:
        return [node+'.'+kind for node in route['pools'][kind]]
    return [route['gateway'] if kind=='tenant' else route['front']+'.'+kind]


def target(route,kind):
    return destinations(route,kind)[0]


async def connect_any(endpoints,offset,connect):
    # No application byte has been sent. Once connected, never retry a stream.
    for i in range(len(endpoints)):
        dest=endpoints[(offset+i)%len(endpoints)]
        try:
            reader,writer=await asyncio.wait_for(connect(dest),1)
            return dest,reader,writer
        except (OSError,TimeoutError):
            continue
    raise ConnectionError("no reachable endpoint")


async def serve(home, *, public=True):
    os.umask(0o077)
    require((home/'disposable').read_text().strip()=='isolated-fleet' and
            not home.stat().st_mode&0o077,'not a rehearsal')
    # A second process can wait on the same kernel lock. Only its current
    # holder may remove stale lab sockets and accept new connections.
    guard=(home/'ingress.lock').open('a')
    fcntl.flock(guard,fcntl.LOCK_EX)
    path=home/'traffic.json'
    selection(path)
    counts={}
    next_index={}
    async def pump(reader,writer):
        while chunk:=await reader.read(65536):
            writer.write(chunk)
            await writer.drain()
        if writer.can_write_eof():
            writer.write_eof()
    async def forward(kind,reader,writer):
        remote=None
        try:
            endpoints=destinations(selection(path),kind)
            offset=next_index.get(kind,0)
            next_index[kind]=(offset+1)%len(endpoints)
            dest,peer,remote=await connect_any(endpoints,offset,lambda d:asyncio.open_unix_connection(str(home/d)))
            counts[dest]=counts.get(dest,0)+1
            async with asyncio.TaskGroup() as group:
                group.create_task(pump(reader,remote))
                group.create_task(pump(peer,writer))
        except (OSError,TimeoutError,ExceptionGroup):
            # A failed connection must never be retried against another writer.
            pass
        finally:
            if remote:
                counts[dest]-=1
                remote.close()
            writer.close()
    listeners=[]
    ongoing=set()
    for kind,port in (('site',18080),('api',18081),('tenant',18443),
                      ('db',0),('primary',0),('tenant',0),('route',0),('queue',0)):
        if port and not public:continue
        def handler(r,w,k=kind):
            task=asyncio.create_task(forward(k,r,w))
            ongoing.add(task)
            task.add_done_callback(ongoing.discard)
        if port:
            srv=await asyncio.start_server(handler,'127.0.0.1',port)
        else:
            addr=home/kind
            if addr.is_socket() and not addr.is_symlink():
                addr.unlink()
            require(not addr.exists() and not addr.is_symlink(),'existing socket')
            srv=await asyncio.start_unix_server(handler,str(addr))
        listeners.append(srv)
    (home/'edge.active').write_text(str(os.getpid()))
    print('ready',flush=True)
    while True:
        tmp=home/'connections.next'
        tmp.write_text(json.dumps(counts))
        os.replace(tmp,home/'connections')
        await asyncio.sleep(.1)

if __name__=='__main__':
    asyncio.run(serve(Path.cwd()))
