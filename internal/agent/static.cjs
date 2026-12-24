const fs = require('node:fs')
const http = require('node:http')
const path = require('node:path')
const {createHash, randomUUID} = require('node:crypto')

const types = {
  '.html':'text/html; charset=utf-8', '.htm':'text/html; charset=utf-8',
  '.css':'text/css', '.js':'text/javascript', '.mjs':'text/javascript',
  '.json':'application/json', '.svg':'image/svg+xml', '.png':'image/png',
  '.jpg':'image/jpeg', '.jpeg':'image/jpeg', '.webp':'image/webp',
  '.avif':'image/avif', '.gif':'image/gif', '.wasm':'application/wasm',
  '.woff2':'font/woff2', '.woff':'font/woff', '.ttf':'font/ttf',
  '.otf':'font/otf', '.ico':'image/x-icon'
}

function diff(previous, current) {
  const changes = {added:[], changed:[], removed:[], unchanged:[]}
  for (const key of Object.keys(current)) {
    const action = !Object.hasOwn(previous,key) ? 'added' :
      previous[key] === current[key] ? 'unchanged' : 'changed'
    changes[action].push(key)
  }
  changes.removed = Object.keys(previous).filter(key => !Object.hasOwn(current,key))
  return changes
}

// Only this trusted static server receives the dedicated service volume.
// The publisher supplies the allowed release IDs; directory contents alone
// never make a failed candidate or an unrelated path readable.
function publish(root, store, ids) {
  if (!ids.length || ids.length > 5 || !ids.every(id => /^[a-f0-9-]{36}$/.test(id))) throw Error('invalid releases')
  const read = name => JSON.parse(fs.readFileSync(name,'utf8'))
  const current = read(path.join(root,'assets.json'))
  const previous = ids.slice(1).map(id => read(path.join(store,id+'.json')).files)
  const names = fs.readdirSync(store)
  let left = 1024 ** 3
  let slots = 100000 - names.length
  for (const name of names) left -= fs.statSync(path.join(store,name)).size
  function commit(dest,size,write) {
    if (fs.existsSync(dest)) return
    left -= size
    if (left < 0 || --slots < 0) throw Error('static version storage limit')
    const tmp = path.join(store,randomUUID()+'.tmp')
    try {
      write(tmp)
      fs.renameSync(tmp,dest)
    } finally {fs.rmSync(tmp,{force:true})}
  }
  const buf = Buffer.alloc(65536)
  for (const [key,hash] of Object.entries(current)) {
    const src = path.join(root,path.extname(key).toLowerCase()==='.css'?'rendered':'app',key)
    const dest = path.join(store,hash)
    commit(dest,fs.statSync(src).size,tmp => {
      fs.copyFileSync(src,tmp,fs.constants.COPYFILE_EXCL)
      const fd = fs.openSync(tmp,'r')
      const h = createHash('sha256')
      try {
        let n
        while ((n = fs.readSync(fd,buf)) > 0) h.update(buf.subarray(0,n))
      } finally {fs.closeSync(fd)}
      if (h.digest('hex') !== hash) throw Error('static version mismatch')
    })
  }
  const changes = diff(previous[0] || {},current)
  const record = JSON.stringify({release:ids[0],base:ids[1] || null,files:current,changes})
  commit(path.join(store,ids[0]+'.json'),Buffer.byteLength(record),tmp=>fs.writeFileSync(tmp,record,{flag:'wx'}))
  return [current,...previous]
}

function handler(root,store,ids) {
  const app = path.join(root,'app')
  const manifests = ids ? publish(root,store,ids) : []
  return (req,res) => {
    res.setHeader('Cache-Control','no-store')
    if (manifests.length) res.setHeader('X-Deploypop-Assets','1')
    if (!['GET','HEAD'].includes(req.method)) return res.writeHead(405).end()
    try {
      const url = new URL(req.url,'http://localhost')
      let file = path.resolve(app,'.'+decodeURIComponent(url.pathname))
      if (file !== app && !file.startsWith(app+'/')) return res.writeHead(404).end()
      let key = path.relative(app,file)
      const versions = url.searchParams.getAll('v')
      // Resolve historical paths before stat: a deleted file may still belong
      // to a live version of the page in a visitor's browser.
      if (manifests.length && versions.some(v=>/^[a-f0-9]{64}$/i.test(v))) {
        const hash = versions[0]
        if (versions.length !== 1 || !manifests.some(m=>Object.hasOwn(m,key) && m[key]===hash))
          return res.writeHead(404).end()
        file = path.join(store,hash)
        if (!req.headers.authorization && !req.headers.cookie && url.search === '?v='+hash)
          res.setHeader('Cache-Control','public, max-age=31536000, immutable')
        const etag = '"'+hash+'"'
        res.setHeader('ETag',etag)
        if (req.headers['if-none-match'] === etag) return res.writeHead(304).end()
      } else {
        if (fs.statSync(file).isDirectory()) file = path.join(file,'index.html')
        key = path.relative(app,file)
        if (manifests.length && /\.html?$/i.test(key)) {
          const rendered = path.join(root,'rendered',key)
          if (fs.existsSync(rendered)) file=rendered
        }
      }
      const stat = fs.statSync(file)
      if (!stat.isFile()) return res.writeHead(404).end()
      res.setHeader('Content-Type',types[path.extname(key).toLowerCase()] || 'application/octet-stream')
      res.setHeader('Content-Length',stat.size)
      if (req.method==='HEAD') return res.end()
      fs.createReadStream(file).on('error',()=>res.destroy()).pipe(res)
    } catch {
      res.setHeader('Cache-Control','no-store')
      res.writeHead(404).end()
    }
  }
}

if (require.main===module) {
  const ids = process.env.DP_ASSET_VERSIONS?.split(',')
  http.createServer(handler('/','/dp-assets',ids)).listen(Number(process.env.PORT),'0.0.0.0')
}
module.exports = {handler}
