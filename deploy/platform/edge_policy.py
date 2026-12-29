"""Sign a complete emergency deny list on an independent operator machine.
No API connection, subscription or access to the publishing key is required.
"""
import argparse, base64, json, os, re, stat, subprocess, tempfile, uuid
from pathlib import Path

def sign(key, suffix, generation, apps):
    info=key.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
        raise ValueError('operator key must be a private regular file')
    if not re.fullmatch(r'[a-z0-9.-]+[.][a-z]+',suffix) or not 0<generation<2**63:
        raise ValueError('invalid scope or sequence')
    ids=sorted({str(uuid.UUID(x)) for x in apps})
    body=json.dumps(dict(Suffix=suffix,Generation=generation,Apps=ids),separators=(',',':')).encode()
    with tempfile.TemporaryDirectory() as d:
        path=Path(d,'body')
        path.write_bytes(body)
        signature=subprocess.check_output(['openssl','pkeyutl','-sign','-rawin','-inkey',key,'-in',path])
    if len(signature)!=64:
        raise ValueError('expected an Ed25519 signing key')
    return json.dumps(dict(Body=base64.b64encode(body).decode(),Signature=base64.b64encode(signature).decode())).encode()

if __name__=='__main__':
    os.umask(0o077)
    parser=argparse.ArgumentParser()
    parser.add_argument('key',type=Path)
    parser.add_argument('suffix')
    parser.add_argument('generation',type=int)
    parser.add_argument('output',type=Path)
    choose=parser.add_mutually_exclusive_group(required=True)
    choose.add_argument('--deny',nargs='+')
    choose.add_argument('--clear',action='store_true')
    args=parser.parse_args()
    data=sign(args.key,args.suffix,args.generation,args.deny or [])
    with args.output.open('xb') as dest:
        dest.write(data)
        dest.flush()
        os.fsync(dest.fileno())
