"""Private operator inventory. One machine is started once per generation."""
import re
from bundle import require

LEGACY = {"manage": ["api","website"], "run": ["gateway","publisher"], "build": ["build-agent"]}
DAEMONS = ("api","gateway","website","publisher","build-agent","worker")
NODE = re.compile("[a-z][a-z0-9-]{0,47}")


class Topology:
    def __init__(self,layout):
        require(isinstance(layout,dict) and layout,"empty topology")
        self.layout = layout
        for name,roles in layout.items():
            require(isinstance(name,str) and NODE.fullmatch(name) and isinstance(roles,list) and roles
                    and all(r in DAEMONS for r in roles) and len(roles)==len(set(roles)), "invalid placement")
        self.groups={role:tuple(sorted(n for n,roles in layout.items() if role in roles)) for role in DAEMONS}
        for role in ("api","publisher","gateway","build-agent","website"):
            require(self.groups[role],"missing "+role)
        require(set(self.groups["website"])<=set(self.groups["api"]),"website requires local API")
        self.order=sorted(layout,key=lambda n:tuple(role not in layout[n] for role in ("api","gateway","publisher"))+(n,))

    def members(self,role,unavailable=()):
        return tuple(n for n in self.groups[role] if n not in unavailable)

    # Compatibility for one-shot operations (e.g. one migration, one backup).
    @property
    def api(self):return self.groups["website"][0]
    @property
    def publisher(self):return self.groups["publisher"][0]
    @property
    def gateway(self):return self.groups["gateway"][0]
    @property
    def builder(self):return self.groups["build-agent"][0]

    def batches(self,width=1):
        require(type(width) is int and width>0,"invalid batch size")
        for i in range(0,len(self.order),width):
            yield self.order[i:i+width]

    def rolling(self,unavailable=()):
        """Never plan the last replica down. A singleton needs a warm slot."""
        down=set(unavailable)
        require(down<=set(self.layout),"unknown unavailable host")
        for n in self.order:
            if n in down:
                continue
            warm=tuple(role for role in self.layout[n] if role in ("api","website","gateway")
                       and not self.members(role, down|{n}))
            yield n,warm
